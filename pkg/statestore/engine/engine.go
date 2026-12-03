package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/enums"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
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

	// DefaultAuxSpillAge is the default age after which hot idempotency and
	// finalization-claim entries become eligible for SpillAux to NVMe.
	DefaultAuxSpillAge = 1 * time.Hour

	// DefaultKeyTTL is the default retention TTL for local TTL keys (24 hours;
	// configurable via WithKeyTTL).
	DefaultKeyTTL = defaultKeyTTL

	// DefaultDeletedRecordTTL is the default retention TTL for deleted-record
	// markers (defaults to KeyTTL; configurable via WithDeletedRecordTTL).
	DefaultDeletedRecordTTL = defaultKeyTTL

	// DefaultLeaseTTL is the default retention TTL for fencing leases (24 hours;
	// configurable via WithLeaseTTL or WithClaimTTL).
	DefaultLeaseTTL = defaultKeyTTL

	// DefaultClaimTTL is an alias for DefaultLeaseTTL.
	DefaultClaimTTL = defaultKeyTTL

	// DefaultWALCheckpointBudget is the default total WAL byte budget above
	// which FlushForWALBudget flushes hot runs pinning old WAL segments.
	DefaultWALCheckpointBudget int64 = 128 << 20

	// defaultDataDirDefragMaxBytesPerSec is the default defrag copy throttle
	// applied when opening an Engine via WithDataDir.
	defaultDataDirDefragMaxBytesPerSec int64 = 100 << 20
)

type engineConfig struct {
	clock               sys.Clock
	arenaBytes          int
	maxRuns             int
	numSprigs           int
	tombstoneTTLSec     uint32
	poisonOnFree        bool
	reclaimHook         ReclaimFunc
	canReclaimTombstone func(slotIdx uint32, ent *RunIndexEntry) bool
	maxIdemEntries      int
	maxClaimEntries     int
	maxOverflowBytes    int64
	preFault            bool

	// Cold tier, LZ4 segmented WAL, and NVMe aux spill options.
	shardID             uint32
	dataDir             string
	walDir              string
	coldFS              sys.FileStore
	coldOpts            []cold.Option
	walFS               sys.FileStore
	walOpts             []wal.Option
	auxSpillFS          sys.FileStore
	auxSpillAge         time.Duration
	keyTTL              time.Duration
	deletedRecordTTL    time.Duration
	claimTTL            time.Duration
	walDelay            time.Duration
	walDelaySet         bool
	walStripes          int
	walStripesSet       bool
	lz4WAL              bool
	lz4WALSet           bool
	flushAgeSec         uint32
	highWaterMark       float64
	walCheckpointBudget int64
	maintInterval       time.Duration
	maintErrHandler     func(error)
	keepReplayBytes     int64

	// Replication, shared per-node WAL, and commit-visibility hooks.
	walCoord           *wal.NodeWALCoordinator
	repHook            ReplicationHook
	mutObserver        MutationObserver
	readCommitWaiter   ReadCommitWaiter
	reclaimHookWithLSN ReclaimWithLSNFunc
	commitTracking     bool
	startFenced        bool
}

// WithClock injects a deterministic or real Clock (defaults to sys.NewRealClock()).
func WithClock(clock sys.Clock) Option {
	return func(c *engineConfig) { c.clock = clock }
}

// WithArenaBytes sets the contiguous anonymous mmap slab arena size (rounded up
// to a multiple of 4 MB; defaults to DefaultArenaBytes = 512 MiB).
func WithArenaBytes(bytes int) Option {
	return func(c *engineConfig) { c.arenaBytes = bytes }
}

// WithMaxRuns sets the off-heap RunIndex capacity (defaults to DefaultMaxRuns).
func WithMaxRuns(n int) Option {
	return func(c *engineConfig) { c.maxRuns = n }
}

// WithNumSprigs sets the number of lock-striped RunIndex sprigs (rounded up to
// a power of 2; defaults to DefaultIndexSprigs = 128).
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

// WithMaxIdemEntries sets the off-heap idempotency store capacity (defaults to
// max(4*maxRuns, 262,144)).
func WithMaxIdemEntries(n int) Option {
	return func(c *engineConfig) { c.maxIdemEntries = n }
}

// WithMaxClaimEntries sets the off-heap finalization claim store capacity
// (defaults to max(4*maxRuns, 262,144)).
func WithMaxClaimEntries(n int) Option {
	return func(c *engineConfig) { c.maxClaimEntries = n }
}

// WithAuxMaxEntries sets the off-heap capacity for both idemStore and
// claimStore independently of WithMaxRuns.
func WithAuxMaxEntries(n int) Option {
	return func(c *engineConfig) {
		c.maxIdemEntries = n
		c.maxClaimEntries = n
	}
}

// WithMaxOverflowBytes bounds total slab bytes assignable to overflow size
// classes (Class 4: 1 MB, Class 5: 4 MB). Zero disables the cap.
func WithMaxOverflowBytes(n int64) Option {
	return func(c *engineConfig) { c.maxOverflowBytes = n }
}

// WithPreFault touches one byte per OS page of the off-heap RunIndex,
// idemStore, and claimStore anonymous mmap regions during New so first-write
// page faults occur at startup rather than on the hot request path (default false).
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
		if interval > 0 {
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

// WithAuxSpillStore configures an explicit sys.FileStore for the NVMe
// idempotency/claim spill store. When nil and a cold store is configured
// (via WithColdStore or WithDataDir), Engine automatically shares the cold
// FileStore (aux-*.seg filenames are completely disjoint from blk-*).
func WithAuxSpillStore(fs sys.FileStore) Option {
	return func(c *engineConfig) { c.auxSpillFS = fs }
}

// WithAuxSpillAge configures the age threshold after which hot idempotency and
// finalization-claim entries become eligible to spill to NVMe via SpillAux
// (default 1h).
func WithAuxSpillAge(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			c.auxSpillAge = d
		}
	}
}

// WithKeyTTL configures the retention TTL for local TTL keys and tombstones
// (default 24h when <= 0).
func WithKeyTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			c.keyTTL = d
		}
	}
}

// WithDeletedRecordTTL configures the retention TTL for deleted-record markers
// (defaults to KeyTTL when <= 0).
func WithDeletedRecordTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			c.deletedRecordTTL = d
		}
	}
}

// WithLeaseTTL configures the retention TTL for fencing leases (default 24h).
func WithLeaseTTL(d time.Duration) Option {
	return WithClaimTTL(d)
}

// WithClaimTTL configures the retention TTL for fencing leases (default 24h).
func WithClaimTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			c.claimTTL = d
		}
	}
}

// WithWALCheckpointBudget configures the total WAL byte threshold above which
// FlushForWALBudget flushes hot runs pinning old WAL segments (default 128 MiB).
func WithWALCheckpointBudget(bytes int64) Option {
	return func(c *engineConfig) {
		if bytes > 0 {
			c.walCheckpointBudget = bytes
		}
	}
}

// WithMaintenanceErrorHandler registers a callback invoked when background
// maintenance encounters an operational error instead of silently discarding it.
func WithMaintenanceErrorHandler(fn func(error)) Option {
	return func(c *engineConfig) { c.maintErrHandler = fn }
}

// Engine is the single-shard off-heap tiered storage engine.
// It stores its 64-byte RunIndex entries, auxiliary idempotency/claim tables,
// and hot run payload chunks in anonymous mmap arenas with zero Go GC pointers
// per run, optionally integrates an LZ4-compressed segmented WAL and 4 MiB
// O_DIRECT cold block store, and implements the complete statev2.RunService,
// statev2.FinalizationClaimAdapter, statev2.MetadataSizeIncrementer, and
// sys.ConservationReporter contracts.
//
// Lock ordering (strictly acyclic):
//
//	lifecycleMu (stripe RLock, or Close LockAll 0..127) -> walCkptMu -> {idemStripe.mu, claimStripe.mu} -> indexSprig.mu -> {SlabAllocator, wal.mu, cold.mu, tombMu}
type Engine struct {
	applyMu      sync.Mutex     // serializes ApplyReplicated; ordered before lifecycleMu
	lifecycleMu  stripedRWMutex
	stageMu      stripedRWMutex // guards primary WAL staging against concurrent Fence()
	reclaimMu    sync.Mutex     // serializes ReclaimWAL off walCkptMu
	walCkptMu    sync.RWMutex   // coordinates ReclaimWAL aux checkpoints with Release/Migrate
	clock        sys.Clock
	initCfg      engineConfig
	alloc        *SlabAllocator
	index        *RunIndex
	idem         *idemStore
	claims       *claimStore
	reclaimHook  ReclaimFunc
	closed       atomic.Bool

	// Cold tier, WAL (private or shared via NodeWALCoordinator), and NVMe aux spill.
	shardID             uint32
	wal                 *wal.WAL
	walCoord            *wal.NodeWALCoordinator
	sharedWAL           bool
	walFS               sys.FileStore
	walInitialBytes     int64
	coldFS              sys.FileStore
	cold                *cold.Store
	auxSpillFS          sys.FileStore
	auxSpill            *auxSpillStore
	auxSpillAge         time.Duration
	auxSpillMu          sync.Mutex
	lastMaintAuxSpillMS atomic.Int64
	keyTTL              time.Duration
	deletedRecordTTL    time.Duration
	claimTTL            time.Duration
	flushAgeSec         uint32
	highWaterMark       float64
	walCheckpointBudget int64
	walDelayNS          atomic.Int64
	term                atomic.Uint64

	// Replication, fencing, committed-read visibility, and recent deletes.
	fenced atomic.Bool
	// replicaOnly is set while this engine is a follower.  stageWAL then
	// refuses client writes, because a client record in the follower WAL makes
	// it differ from the primary WAL.  unfenceMu orders Unfence and
	// UnfenceFollower.
	replicaOnly           atomic.Bool
	unfenceMu             sync.Mutex
	committedLSN          atomic.Uint64
	appliedLSN            atomic.Uint64
	coldMaxFlushedLSN     atomic.Uint64
	auxSpillMaxLSN        atomic.Uint64
	commitWaitEnabled     atomic.Bool
	commitTrackingEnabled atomic.Bool
	commitWaitMu          sync.Mutex
	commitWaitCh          chan struct{}
	hookMu                sync.RWMutex
	repHook               ReplicationHook
	mutObserver           MutationObserver
	readCommitWaiter      ReadCommitWaiter
	reclaimHookWithLSN    ReclaimWithLSNFunc
	replayActive          atomic.Int32
	inWALRecovery         atomic.Bool
	recentDelMu           sync.Mutex
	recentDeletes         []DeletedTombstoneInfo

	// Catchup cold-dedup state preserved across ResetFromColdSnapshot -> ApplyReplicated
	// (protected by applyMu).
	catchupColdFlushedLSN    map[ulid.ULID]uint64
	catchupColdMaxFlushedLSN uint64

	// Unapplied durable replicated records buffered on followers until
	// LeaderCommittedLSN advances or promotion flushes them (protected by applyMu).
	pendingReplicated []wal.Record
	// pendingMinLSN mirrors pendingReplicated[0].LSN (or 1 when front LSN is 0;
	// 0 when pendingReplicated is empty) so checkpoint/tombstone/barrier paths
	// can atomically clamp strictly below the first unapplied record.
	pendingMinLSN atomic.Uint64

	// Run age at Delete histogram buckets for canary FlushAge tuning:
	// [0]<=1s, [1]<=10s, [2]<=60s, [3]<=5m, [4]<=15m, [5]<=1h, [6]<=24h, [7]>24h.
	runAgeAtDelete [8]atomic.Uint64

	recovery recoveryStats

	// Background maintenance worker (optional, enabled via WithBackgroundMaintenance).
	maintInterval          time.Duration
	maintErrHandler        func(error)
	keepReplayBytes        int64
	maintStop              chan struct{}
	maintStopOnce          sync.Once
	maintWG                sync.WaitGroup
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

	// Snapshot install pause flag so background flushes, maintenance, and
	// ReclaimWAL do not touch cold/aux state between WipeColdAndAuxForInstall
	// and ResetFromColdSnapshot. needsCatchup latches true across an incomplete
	// install (including crash recovery of install.inprogress) until catchup
	// completes.
	snapshotInstalling atomic.Bool
	needsCatchup       atomic.Bool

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

	// Slow-primary telemetry (fixed-size lock-free sliding windows and active
	// primary mutation counter).
	inFlightMutations atomic.Int32
	applyLatency      latencyRing
	coldReadLatency   latencyRing

	// Per-block Tombstone GC and unpersisted cold-delete tracking (leaf lock).
	userCanReclaimTomb     func(slotIdx uint32, ent *RunIndexEntry) bool
	tombMu                 sync.Mutex
	unpersistedColdDeletes map[ulid.ULID][]unpersistedColdDelete
	// coldDeletesAwaitingCommit holds the cold deletes of Delete and Migrate
	// records above the commit point, from calls that returned before the
	// commit and from a restart or rebuild replay.  tombMu guards it.  a
	// rebuild clears it, and each record that the rebuild replays does its
	// own cold delete.
	coldDeletesAwaitingCommit map[ulid.ULID][]coldDeleteAwaitingCommit

	// applyClaimReleasesMu serializes applyCommittedClaimReleases so parked
	// claim ops apply strictly in ascending WAL LSN order and concurrent
	// callers wait for committed ops to materialize before proceeding.
	// Always acquired outside lifecycleMu, walCkptMu, auxSpillMu, claims.mu,
	// and pendingClaimReleaseMu.
	applyClaimReleasesMu sync.Mutex

	// In-flight spilled-claim Release WAL LSN pins (leaf lock) so ReclaimWAL
	// never advances past a RecReleaseFinalization before IsReleased:true is
	// durably persisted to auxSpill.
	pendingClaimReleaseMu sync.Mutex
	pendingClaimReleases  map[uint64]int
	// claimReleasesAwaitingCommit maps the LSN of each release (or subsequent
	// re-claim) record that a restart or bounded rebuild replayed above the
	// commit point to its pending op, and each LSN has a pin in
	// pendingClaimReleases. applyCommittedClaimReleases applies ready ops in
	// ascending LSN order once committed. pendingClaimReleaseMu guards it, and
	// a rebuild clears it.
	claimReleasesAwaitingCommit map[uint64]awaitingClaimOp
	// claimReleaseWaitCh is closed when a pin leaves pendingClaimReleases, so
	// FlushDirtyForSnapshot wakes up.  pendingClaimReleaseMu guards it.
	claimReleaseWaitCh chan struct{}
	// pendingClaimReleaseOverrides retains IsReleased:true overrides whose
	// SpillClaims write failed or whose spill rolled back while an earlier
	// spilled copy existed in auxSpill.  pendingClaimReleaseMu guards it, and a
	// rebuild or snapshot reset clears it.
	pendingClaimReleaseOverrides map[claimReleaseKey]pendingClaimReleaseOverride
	// spillingReleaseLSNs maps an in-flight spilling claim released via
	// ReleaseFinalizationByID to its WAL LSN (pinned in pendingClaimReleases)
	// until the spiller persists IsReleased:true, rolls back without an older
	// spilled copy, or transfers the pin into pendingClaimReleaseOverrides.
	spillingReleaseLSNs map[claimReleaseKey]uint64
}

type pendingClaimReleaseOverride struct {
	entry  spilledClaimEntry
	walLSN uint64
}

type awaitingClaimOp struct {
	key         claimReleaseKey
	expiresAtMS int64
	isClaim     bool
}

var (
	_ statev2.MetadataSizeIncrementer = (*Engine)(nil)
	_ sys.ConservationReporter        = (*Engine)(nil)
)

func defaultAuxCapForMaxRuns(maxRuns int) int {
	capN := defaultAuxMaxEntries
	if maxRuns > 0 {
		if maxRuns > maxAuxEntries/4 {
			return maxAuxEntries
		}
		if 4*maxRuns > capN {
			capN = 4 * maxRuns
		}
	}
	return capN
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

// New constructs an off-heap tiered Engine with the provided options.
// When a cold store and/or WAL is configured, New automatically recovers cold
// blocks and replays WAL records before returning.
func New(opts ...Option) (*Engine, error) {
	cfg := engineConfig{
		arenaBytes:          DefaultArenaBytes,
		maxRuns:             DefaultMaxRuns,
		numSprigs:           DefaultIndexSprigs,
		tombstoneTTLSec:     DefaultTombstoneTTLSec,
		walStripes:          1,
		lz4WAL:              true,
		flushAgeSec:         uint32(DefaultFlushAge / time.Second),
		highWaterMark:       DefaultHighWaterMark,
		auxSpillAge:         DefaultAuxSpillAge,
		keyTTL:              DefaultKeyTTL,
		claimTTL:            DefaultLeaseTTL,
		walCheckpointBudget: DefaultWALCheckpointBudget,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.keyTTL <= 0 {
		cfg.keyTTL = DefaultKeyTTL
	}
	if cfg.deletedRecordTTL <= 0 {
		cfg.deletedRecordTTL = cfg.keyTTL
	}
	if cfg.claimTTL <= 0 {
		cfg.claimTTL = DefaultLeaseTTL
	}
	if cfg.clock == nil {
		cfg.clock = sys.NewRealClock()
	}

	// Resolve Cold, WAL, and AuxSpill FileStores.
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

	auxSpillFS := cfg.auxSpillFS
	if auxSpillFS == nil && coldFS != nil {
		auxSpillFS = coldFS
	}

	var (
		coldStore *cold.Store
		walStore  *wal.WAL
		sharedWAL bool
		engRef    atomic.Pointer[Engine]
	)
	if cfg.walCoord != nil {
		walStore = cfg.walCoord.WAL()
		sharedWAL = true
	}
	if coldFS != nil {
		cOpts := make([]cold.Option, 0, 3+len(cfg.coldOpts))
		// A cold tombstone persisted before its WAL record is durable (and
		// committed when replication is active) could delete a run whose
		// Delete was lost on crash or primary deposition.
		cOpts = append(cOpts, cold.WithClock(cfg.clock), cold.WithDurableLSN(func() uint64 {
			if eng := engRef.Load(); eng != nil {
				return eng.coldTombstoneDurableLSN()
			}
			if walStore == nil {
				return 0
			}
			if walStore.PerShardLSN() {
				return walStore.ShardDurableLSN(cfg.shardID)
			}
			return walStore.DurableLSN()
		}))
		if usedDataDir {
			cOpts = append(cOpts, cold.WithDefragMaxBytesPerSec(defaultDataDirDefragMaxBytesPerSec))
		}
		cOpts = append(cOpts, cfg.coldOpts...)
		var err error
		coldStore, err = cold.Open(coldFS, cOpts...)
		if err != nil {
			return nil, fmt.Errorf("engine: open cold store: %w", err)
		}
	}

	if !sharedWAL && walFS != nil {
		wOpts := make([]wal.Option, 0, 5+len(cfg.walOpts))
		wOpts = append(wOpts, wal.WithClock(cfg.clock), wal.WithLZ4(cfg.lz4WAL), wal.WithWALDelay(cfg.walDelay))
		wOpts = append(wOpts, cfg.walOpts...)
		if cfg.lz4WALSet {
			wOpts = append(wOpts, wal.WithLZ4(cfg.lz4WAL))
		}
		if cfg.walDelaySet {
			wOpts = append(wOpts, wal.WithWALDelay(cfg.walDelay))
		}
		if cfg.walStripesSet {
			wOpts = append(wOpts, wal.WithStripes(cfg.walStripes))
		}
		var err error
		walStore, err = wal.Open(walFS, wOpts...)
		if err != nil {
			if coldStore != nil {
				_ = coldStore.Close()
			}
			return nil, fmt.Errorf("engine: open wal: %w", err)
		}
	}

	var auxSpill *auxSpillStore
	if auxSpillFS != nil {
		var err error
		auxSpill, err = openAuxSpillStoreWithCutoff(auxSpillFS, cfg.clock, 0)
		if err != nil {
			if walStore != nil && !sharedWAL {
				_ = walStore.Close()
			}
			if coldStore != nil {
				_ = coldStore.Close()
			}
			return nil, fmt.Errorf("engine: open aux spill store: %w", err)
		}
	}

	closeBackends := func() {
		if auxSpill != nil {
			_ = auxSpill.Close()
		}
		if walStore != nil && !sharedWAL {
			_ = walStore.Close()
		}
		if coldStore != nil {
			_ = coldStore.Close()
		}
	}

	alloc, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       cfg.arenaBytes,
		PoisonOnFree:     cfg.poisonOnFree,
		MaxOverflowBytes: cfg.maxOverflowBytes,
	})
	if err != nil {
		closeBackends()
		return nil, err
	}
	idx, err := NewRunIndex(cfg.maxRuns, cfg.numSprigs, cfg.tombstoneTTLSec)
	if err != nil {
		_ = alloc.Close()
		closeBackends()
		return nil, err
	}

	idemCap := cfg.maxIdemEntries
	if idemCap == 0 {
		idemCap = defaultAuxCapForMaxRuns(cfg.maxRuns)
	}
	idem, err := newIdemStoreWithCap(idemCap)
	if err != nil {
		_ = idx.Close()
		_ = alloc.Close()
		closeBackends()
		return nil, err
	}

	claimCap := cfg.maxClaimEntries
	if claimCap == 0 {
		claimCap = defaultAuxCapForMaxRuns(cfg.maxRuns)
	}
	claims, err := newClaimStoreWithCap(claimCap)
	if err != nil {
		_ = idem.Close()
		_ = idx.Close()
		_ = alloc.Close()
		closeBackends()
		return nil, err
	}

	if cfg.preFault {
		idx.PreFault()
		idem.PreFault()
		claims.PreFault()
	}

	if auxSpill != nil {
		claims.advanceNextToken(auxSpill.MaxClaimToken())
	}
	idem.keyTTLMS = cfg.keyTTL.Milliseconds()
	idem.deletedRecordTTLMS = cfg.deletedRecordTTL.Milliseconds()
	claims.claimTTLMS = cfg.claimTTL.Milliseconds()

	e := &Engine{
		clock:                  cfg.clock,
		initCfg:                cfg,
		alloc:                  alloc,
		index:                  idx,
		idem:                   idem,
		claims:                 claims,
		reclaimHook:            cfg.reclaimHook,
		reclaimHookWithLSN:     cfg.reclaimHookWithLSN,
		repHook:                cfg.repHook,
		mutObserver:            cfg.mutObserver,
		readCommitWaiter:       cfg.readCommitWaiter,
		shardID:                cfg.shardID,
		wal:                    walStore,
		walCoord:               cfg.walCoord,
		sharedWAL:              sharedWAL,
		walFS:                  walFS,
		walInitialBytes:        sumWALSegmentBytes(walFS),
		coldFS:                 coldFS,
		cold:                   coldStore,
		auxSpillFS:             auxSpillFS,
		auxSpill:               auxSpill,
		auxSpillAge:            cfg.auxSpillAge,
		keyTTL:                 cfg.keyTTL,
		deletedRecordTTL:       cfg.deletedRecordTTL,
		claimTTL:               cfg.claimTTL,
		flushAgeSec:            cfg.flushAgeSec,
		highWaterMark:          cfg.highWaterMark,
		walCheckpointBudget:    cfg.walCheckpointBudget,
		maintInterval:          cfg.maintInterval,
		maintErrHandler:        cfg.maintErrHandler,
		keepReplayBytes:        cfg.keepReplayBytes,
		userCanReclaimTomb:     cfg.canReclaimTombstone,
		unpersistedColdDeletes: make(map[ulid.ULID][]unpersistedColdDelete),
		pendingClaimReleases:   make(map[uint64]int),
	}
	e.flushCond = sync.NewCond(&e.flushMu)
	e.applyBatchCond = sync.NewCond(&e.applyBatchMu)
	e.coldDelCond = sync.NewCond(&e.coldDelMu)
	e.snapshotPauseCond = sync.NewCond(&e.snapshotPauseMu)
	e.walDelayNS.Store(int64(cfg.walDelay))
	if cfg.startFenced {
		e.fenced.Store(true)
	}
	if cfg.commitTracking {
		e.commitTrackingEnabled.Store(true)
	}
	e.refreshCommitTrackingLocked()
	engRef.Store(e)
	if walStore != nil {
		// the WAL can reclaim every record of the shard, so replay finds no
		// term.  the segment header keeps the last term of the shard, and the
		// WAL rejects a record below it.
		st, _ := walStore.ShardState(e.shardID)
		e.term.Store(st.LastTerm)
		durableLSN := st.DurableLSN
		if !walStore.PerShardLSN() {
			durableLSN = walStore.DurableLSN()
		}
		if e.commitTrackingEnabled.Load() {
			// Initialize committedLSN from the durably persisted commit point
			// (or max(0, ckpt-1)), capped at durableLSN, so committed state
			// already materialized outside the WAL is immediately known
			// committed while anything strictly above stays uncommitted until
			// confirmed by the primary.
			initCommit := walStore.CommittedLSN(e.shardID)
			if ckpt := walStore.Checkpoint(e.shardID); ckpt > 0 && ckpt-1 > initCommit {
				initCommit = ckpt - 1
			}
			if initCommit > durableLSN {
				initCommit = durableLSN
			}
			e.committedLSN.Store(initCommit)
			if initCommit > 0 {
				walStore.RecordCommittedLSN(e.shardID, initCommit)
			}
		} else {
			e.committedLSN.Store(durableLSN)
		}
	}
	if cfg.walCoord != nil {
		cfg.walCoord.RegisterShard(cfg.shardID)
	}

	if coldStore != nil || walStore != nil {
		idx.CanReclaimTombstone = e.canReclaimTombstone
	} else {
		idx.CanReclaimTombstone = cfg.canReclaimTombstone
	}

	if coldStore != nil || walStore != nil {
		if err := e.recoverFromDisk(); err != nil {
			_ = e.Close()
			return nil, err
		}
	}
	if !e.needsCatchup.Load() {
		e.appliedLSN.Store(e.shardDurableLSN())
	}
	e.seedClaimNextToken()

	runMaint := e.maintInterval > 0 && (coldStore != nil || walStore != nil || auxSpill != nil)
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

func (e *Engine) reportMaintErr(err error) {
	if err == nil || e.maintErrHandler == nil {
		return
	}
	if errors.Is(err, ErrEngineClosed) || errors.Is(err, ErrFenced) || errors.Is(err, cold.ErrNoEligibleBlock) {
		return
	}
	e.maintErrHandler(err)
}

func (e *Engine) maintenanceLoop() {
	defer e.maintWG.Done()
	tickCh := make(chan struct{}, 1)
	for {
		timer := e.clock.AfterFunc(e.maintInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
		select {
		case <-e.maintStop:
			timer.Stop()
			return
		case <-tickCh:
		}
		if e.closed.Load() {
			return
		}
		e.runMaintenanceOnce()
	}
}

func (e *Engine) runMaintenanceOnce() {
	stopped := func() bool {
		if e.closed.Load() || e.snapshotInstalling.Load() || e.fenced.Load() {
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
	if stopped() {
		return
	}
	if e.cold != nil {
		if stopped() {
			return
		}
		_, err := e.FlushForPressure()
		e.reportMaintErr(err)
		if stopped() {
			return
		}
		_, err = e.FlushAgedRuns()
		e.reportMaintErr(err)
		if stopped() {
			return
		}
		_, err = e.FlushForWALBudget()
		e.reportMaintErr(err)
	}
	if e.auxSpill != nil {
		if stopped() {
			return
		}
		e.reportMaintErr(e.maybeSpillAuxMaintenance())
	}
	if e.cold != nil {
		if stopped() {
			return
		}
		e.reportMaintErr(e.FlushTombstones())
		if stopped() {
			return
		}
		e.reportMaintErr(e.maybeSealIdleColdBlock())
	}
	if e.wal != nil && !e.fenced.Load() {
		if stopped() {
			return
		}
		if e.walCheckpointBudget > 0 {
			wst := e.WALStats()
			if e.walRetainedBytes(wst) > e.walCheckpointBudget && wst.SealedSegments == 0 {
				e.lifecycleMu.RLock(0)
				if !e.closed.Load() && !e.fenced.Load() && e.wal != nil {
					e.reportMaintErr(e.wal.SealActiveSegment())
				}
				e.lifecycleMu.RUnlock(0)
			}
		}
		if stopped() || e.fenced.Load() {
			return
		}
		_, err := e.ReclaimWAL(e.keepReplayBytes)
		e.reportMaintErr(err)
	}
	if e.cold != nil {
		if stopped() {
			return
		}
		_, err := e.DefragStep()
		e.reportMaintErr(err)
	}
}

// Close flushes/closes the WAL, cold store, and aux spill store (when
// configured) and releases all anonymous mmap regions owned by the Engine
// after waiting for all in-flight operations to complete. It is idempotent and
// safe to call concurrently with any Engine method.
func (e *Engine) Close() error {
	e.stopMaintenance()
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()

	if e.closed.Swap(true) {
		return nil
	}
	if e.auxSpill != nil && !e.fenced.Load() && (e.wal == nil || !e.wal.Halted()) && e.hasPendingClaimReleaseOverrides() {
		e.auxSpillMu.Lock()
		_ = e.drainPendingClaimReleaseOverridesLocked()
		e.auxSpillMu.Unlock()
	}
	e.pendingReplicated = nil
	e.pendingMinLSN.Store(0)
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
	e.notifyFlushDone()
	e.notifyColdDeleteDone()
	e.notifyApplyBatchDone()
	var firstErr error
	if e.sharedWAL {
		if e.wal != nil && !e.wal.Halted() {
			if err := e.wal.Flush(); err != nil && !errors.Is(err, wal.ErrWALClosed) && firstErr == nil {
				firstErr = err
			}
		}
		if e.walCoord != nil {
			e.walCoord.UnregisterShard(e.shardID)
		}
	} else if e.wal != nil {
		if err := e.wal.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.cold != nil {
		if err := e.cold.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.auxSpill != nil {
		if err := e.auxSpill.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := e.index.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := e.alloc.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := e.idem.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := e.claims.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// AbandonAfterCrash simulates abrupt process death (power loss / SIGKILL)
// without flushing, syncing, or writing anything to the WAL or cold FileStores.
// It marks the Engine closed and releases its off-heap anonymous mmap regions
// so crash-recovery tests do not leak virtual memory mappings while preserving
// true post-crash disk state.
func (e *Engine) AbandonAfterCrash() {
	e.stopMaintenance()
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()

	if e.closed.Swap(true) {
		return
	}
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
	// Intentionally detach e.wal, e.cold, and e.auxSpill WITHOUT calling Close()
	// because Close() flushes and Fdatasyncs pending WAL/tombstone buffers to disk.
	e.wal = nil
	e.cold = nil
	e.auxSpill = nil
	_ = e.index.Close()
	_ = e.alloc.Close()
	_ = e.idem.Close()
	_ = e.claims.Close()
}

// ResourceStats implements sys.ConservationReporter for exact leak detection.
func (e *Engine) ResourceStats() sys.ResourceStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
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
	if e.wal != nil {
		st.PinnedWALSegments = e.wal.PinnedSegments()
	}
	return st
}

// SlabStats returns detailed slab arena statistics.
func (e *Engine) SlabStats() SlabStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return SlabStats{}
	}
	return e.alloc.Stats()
}

// IdemStats returns point-in-time occupancy, capacity, and fail-closed
// rejection statistics for the off-heap idempotency store.
func (e *Engine) IdemStats() AuxStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return AuxStats{}
	}
	return e.idem.Stats()
}

// ClaimStats returns point-in-time occupancy, capacity, and fail-closed
// rejection statistics for the off-heap finalization claim store.
func (e *Engine) ClaimStats() AuxStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return AuxStats{}
	}
	return e.claims.Stats()
}

// WALStats returns a point-in-time snapshot of WAL metrics (zero value if no
// WAL is configured).
func sumWALSegmentBytes(fs sys.FileStore) int64 {
	if fs == nil {
		return 0
	}
	names, err := fs.List()
	if err != nil {
		return 0
	}
	var total int64
	for _, name := range names {
		if !strings.HasPrefix(name, "wal-") || !strings.HasSuffix(name, ".seg") {
			continue
		}
		f, oErr := fs.Open(name)
		if oErr != nil {
			continue
		}
		if sz, sErr := f.Size(); sErr == nil && sz > 0 {
			total += sz
		}
		_ = f.Close()
	}
	return total
}

func (e *Engine) walRetainedBytes(wst wal.Stats) int64 {
	if e.wal == nil {
		return 0
	}
	if wst.ReclaimedSegments == 0 {
		return e.walInitialBytes + wst.DiskBytesWritten
	}
	if e.walFS != nil {
		if total := sumWALSegmentBytes(e.walFS); total > 0 || wst.Segments == 0 {
			return total
		}
	}
	return wst.DiskBytesWritten
}

// AuxSpillStats returns point-in-time metrics for the NVMe aux spill store
// (zero value when aux spill is not configured).
func (e *Engine) AuxSpillStats() AuxSpillStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.auxSpill == nil {
		return AuxSpillStats{}
	}
	return e.auxSpill.Stats()
}

// RunAgeAtDeleteHistogram returns the 8-bucket run lifetime distribution at
// Delete time for canary FlushAge tuning:
// [0]<=1s, [1]<=10s, [2]<=60s, [3]<=5m, [4]<=15m, [5]<=1h, [6]<=24h, [7]>24h.
func (e *Engine) RunAgeAtDeleteHistogram() [8]uint64 {
	var out [8]uint64
	for i := range e.runAgeAtDelete {
		out[i] = e.runAgeAtDelete[i].Load()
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
	e.runAgeAtDelete[bucket].Add(1)
}

// maybeSpillAuxMaintenance throttles scheduled age-based SpillAux calls to at
// most once per min(auxSpillAge, 1h) so 1-second maintenance ticks do not
// create thousands of tiny spill segments, while still spilling immediately
// whenever any hot aux stripe exceeds 70% occupancy and always pruning expired
// 24h spill files.
func (e *Engine) maybeSpillAuxMaintenance() error {
	if e.auxSpill == nil || e.snapshotInstalling.Load() {
		return nil
	}
	nowMS := e.nowMS()
	intervalMS := e.auxSpillAge.Milliseconds()
	if intervalMS <= 0 || intervalMS > auxSpillHourBucketMS {
		intervalMS = auxSpillHourBucketMS
	}
	lastMS := e.lastMaintAuxSpillMS.Load()
	due := lastMS == 0 || nowMS-lastMS >= intervalMS
	if !due && !e.auxHasHighOccupancyStripe() {
		_, err := e.auxSpill.PruneExpired(e.sweepCutoffMS())
		return err
	}
	_, _, err := e.SpillAux()
	if err == nil {
		e.lastMaintAuxSpillMS.Store(nowMS)
	}
	return err
}

func (e *Engine) auxHasHighOccupancyStripe() bool {
	for i := range e.idem.stripes {
		st := &e.idem.stripes[i]
		capSlots := len(st.slots)
		if capSlots > 0 && int(st.liveCount.Load())*10 > capSlots*7 {
			return true
		}
	}
	for i := range e.claims.stripes {
		st := &e.claims.stripes[i]
		capSlots := len(st.slots)
		if capSlots > 0 && int(st.liveCount.Load())*10 > capSlots*7 {
			return true
		}
	}
	return false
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
	stripe := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return RunIndexEntry{}, false
	}
	return e.index.Lookup(runID)
}

// VisitStepChunks invokes fn for each raw off-heap step chunk belonging to id
// while holding lifecycleMu.RLock and the run's sprig RLock. For small runs
// whose framed steps reside inline inside HeadChunk, VisitStepChunks synthesizes
// a single framed chunk buffer with the standard 16-byte chunk header so callers
// observe uniform step-chunk framing regardless of inline vs external layout.
func (e *Engine) VisitStepChunks(id statev2.ID, fn func(chunk []byte, used int) error) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statestore.ErrNotFound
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

const followerExpiryGrace = time.Hour

func (e *Engine) nowMS() int64 {
	return e.clock.NowMS()
}

// sweepCutoffMS returns the expiration cutoff for background sweeping, spilling,
// pruning, and WAL checkpoint collection. Followers and fenced nodes subtract
// followerExpiryGrace so a local clock ahead of the primary never evicts live
// claims or idempotency entries.
func (e *Engine) sweepCutoffMS() int64 {
	nowMS := e.nowMS()
	if e.replicaOnly.Load() || e.fenced.Load() {
		return nowMS - followerExpiryGrace.Milliseconds()
	}
	return nowMS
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
// lifecycleMu so synchronous or deferred release() calls can safely acquire
// lifecycleMu.RLock without risking recursive-RLock deadlocks with Close().
// origAlloc and hint MUST be captured while lifecycleMu.RLock is held so
// release() skips freeing if RebuildFromWAL or ResetFromColdSnapshot swapped
// e.alloc in the meantime.
func (e *Engine) invokeReclaimHook(origAlloc *SlabAllocator, hint uint32, runID ulid.ULID, gen uint32, walLSN uint64, head SlabHandle) {
	if head == InvalidHandle || !e.hasReclaimHook() {
		return
	}
	var done atomic.Bool
	release := func() {
		if !done.CompareAndSwap(false, true) {
			return
		}
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
		if e.closed.Load() || e.alloc != origAlloc {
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
	switch ent.TierState {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		h := SlabHandle(ent.HotHandle)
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
		return InvalidHandle, nil, statestore.ErrNotFound
	default:
		return InvalidHandle, nil, ErrInvalidHandle
	}
}

// --- Record lifecycle: Create / Delete / Exists / LookupLocalKey ---

func dedupLocalKeys(dst []statestore.Key128, src []statestore.Key128) []statestore.Key128 {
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

// Create atomically initializes a record and its local TTL keys.
//
// Fail-closed: if an off-heap key stripe is full of unexpired entries, Create
// rolls back all allocations and returns ErrIdemFull.
func (e *Engine) Create(ctx context.Context, s statev2.CreateState, keys statestore.RecordKeys) (statev2.State, error) {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		e.inFlightMutations.Add(1)
		defer e.endPrimaryMutation(e.clock.MonoNow())
	}
	id := s.Metadata.ID
	lockStripe := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(lockStripe)
		defer e.lifecycleMu.RUnlock(lockStripe)
	}
	if e.closed.Load() {
		return statev2.State{}, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return statev2.State{}, ErrFenced
	}
	if len(s.Events) > 0 && s.SerializedEvents.Len() > 0 {
		return statev2.State{}, errors.New("engine: CreateState must not specify both Events and SerializedEvents")
	}

	// Perform all event validation, marshaling, length checks, and binary
	// encoding BEFORE acquiring idemStripe.mu or sprig.mu (MetaAux, Events,
	// StepInputs, and Steps are all independent of RunID).
	evts, eventSize, err := normalizeEvents(s.MaterializeEvents())
	if err != nil {
		return statev2.State{}, err
	}
	if uint64(eventSize) > math.MaxUint32 {
		return statev2.State{}, ErrChunkTooLarge
	}
	encodedEventsLen, err := encodedEventsSize(evts)
	if err != nil {
		return statev2.State{}, err
	}

	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	idemExpiresAtMS := nowMS + e.keyTTL.Milliseconds()
	if rc != nil && rc.idemExpMS > 0 {
		idemExpiresAtMS = rc.idemExpMS
	}

	var localKeyBuf [4]statestore.Key128
	localKeys := dedupLocalKeys(localKeyBuf[:0], keys.LocalKeys)

	var metaAuxScratch [256]byte
	metaAux, err := encodeMetaAuxInto(metaAuxScratch[:0], &s.Metadata.Config, metaAuxKeys{
		LocalKeys:       localKeys,
		GlobalKey:       keys.GlobalKey,
		IdemExpiresAtMS: idemExpiresAtMS,
	})
	if err != nil {
		return statev2.State{}, err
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
			return statev2.State{}, err
		}
	}

	var stepInputs map[string]json.RawMessage
	stateSize := int64(eventSize)
	if len(s.StepInputs) > 0 {
		stepInputs = make(map[string]json.RawMessage, len(s.StepInputs))
		for _, st := range s.StepInputs {
			raw, err := json.Marshal(st.Data)
			if err != nil {
				return statev2.State{}, fmt.Errorf("engine: marshal step input: %w", err)
			}
			if prev, dup := stepInputs[st.ID]; dup {
				stateSize -= int64(len(prev))
			}
			stepInputs[st.ID] = raw
			stateSize += int64(len(raw))
		}
	}

	var encodedStepInputs []byte
	if len(stepInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(stepInputs)
		if err != nil {
			return statev2.State{}, err
		}
	}

	type marshaledStep struct {
		id  string
		raw []byte
	}
	var steps []marshaledStep
	if len(s.Steps) > 0 {
		steps = make([]marshaledStep, 0, len(s.Steps))
		seenSteps := make(map[string]int, len(s.Steps))
		for _, st := range s.Steps {
			if len(st.ID) > math.MaxUint16 {
				return statev2.State{}, fmt.Errorf("engine: stepID length %d exceeds uint16", len(st.ID))
			}
			raw, err := json.Marshal(st.Data)
			if err != nil {
				return statev2.State{}, fmt.Errorf("engine: marshal step: %w", err)
			}
			if prevIdx, dup := seenSteps[st.ID]; dup {
				stateSize -= int64(len(steps[prevIdx].raw))
				steps[prevIdx].raw = raw
				stateSize += int64(len(raw))
				continue
			}
			if prevIn, hadIn := stepInputs[st.ID]; hadIn {
				stateSize -= int64(len(prevIn))
			}
			seenSteps[st.ID] = len(steps)
			steps = append(steps, marshaledStep{id: st.ID, raw: raw})
			stateSize += int64(len(raw))
		}
	}
	if stateSize < 0 || stateSize > math.MaxUint32 {
		return statev2.State{}, fmt.Errorf("engine: invalid StateSize %d", stateSize)
	}

	var idemKeyStack [4]idemKey
	lockKeys := idemKeyStack[:0]
	for _, lk := range localKeys {
		lockKeys = append(lockKeys, idemKey(lk))
	}

	var claimedStack [4]bool
	var claimed []bool
	if len(lockKeys) <= len(claimedStack) {
		claimed = claimedStack[:len(lockKeys)]
	} else {
		claimed = make([]bool, len(lockKeys))
	}
	var spilledClaimStack [4]bool
	var spilledClaim []bool
	if len(lockKeys) <= len(spilledClaimStack) {
		spilledClaim = spilledClaimStack[:len(lockKeys)]
	} else {
		spilledClaim = make([]bool, len(lockKeys))
	}

	hint := lockStripe

	// Lock ordering invariant: ALWAYS acquire idemStripes (sorted ascending)
	// BEFORE sprig.mu to eliminate any possibility of AB-BA lock inversion.
	var (
		lockedStripes   lockedIdemStripes
		sp              *indexSprig
		bi              uint32
		reuseSlot       uint32
		checkedSpillGen uint64
	)
	for {
		lockedStripes = e.idem.lockStripesSorted(lockKeys)
		for i := range claimed {
			claimed[i] = rc != nil
		}

		// Inspect hot idemStore entries for all local keys.
		retryLoop := false
		for i, ik := range lockKeys {
			if claimed[i] {
				continue
			}
			st := e.idem.stripeForKey(ik)
			existing := st.getActiveLocked(ik, nowMS)
			if existing == nil {
				continue
			}
			if rc == nil && (e.commitWaitEnabled.Load() || e.commitTrackingEnabled.Load()) && existing.walLSN > e.committedLSN.Load() {
				waitLSN := existing.walLSN
				lockedStripes.unlock()
				if rc == nil || !rc.holdLifecycle {
					e.lifecycleMu.RUnlock(lockStripe)
				}
				err := e.waitCommittedLSN(ctx, waitLSN)
				if rc == nil || !rc.holdLifecycle {
					e.lifecycleMu.RLock(lockStripe)
				}
				if err != nil {
					return statev2.State{}, err
				}
				if e.closed.Load() {
					return statev2.State{}, ErrEngineClosed
				}
				if e.fenced.Load() {
					return statev2.State{}, ErrFenced
				}
				retryLoop = true
				break
			}
			if existing.isTombstone {
				origRunID := existing.runID
				lockedStripes.unlock()
				return tombstoneState(s.Metadata, origRunID), statestore.ErrTombstoned
			}
			// Check whether the claimed RunID exists or was tombstoned in RunIndex.
			existRunID := existing.runID
			existHint := uint32(e.index.SprigFor(existRunID))
			rsp, rbi, rok := e.index.tryRLockSprig(existRunID)
			if !rok {
				lockedStripes.unlock()
				return statev2.State{}, ErrEngineClosed
			}
			_, ent, found := rsp.findLocked(rbi, existRunID)
			if found {
				if ent.IsLive() {
					if ent.TierState == TierHot || (ent.TierState == TierFlushing && ent.ColdLoc == 0) {
						st, err := e.buildStateForEntryLocked(ent, existHint)
						rsp.mu.RUnlock()
						lockedStripes.unlock()
						if err != nil {
							return statev2.State{}, err
						}
						return st, statestore.ErrAlreadyExists
					}
					rsp.mu.RUnlock()
					lockedStripes.unlock()
					st, err := e.loadStateUnlocked(existRunID, existHint)
					if err != nil {
						if errors.Is(err, statestore.ErrNotFound) {
							retryLoop = true
							break
						}
						return statev2.State{}, err
					}
					return st, statestore.ErrAlreadyExists
				}
				if ent.TierState == TierTombstone {
					rsp.mu.RUnlock()
					existing.isTombstone = true
					if e.wal != nil && existing.walLSN == 0 {
						existing.walLSN = 1
					}
					lockedStripes.unlock()
					return tombstoneState(s.Metadata, existRunID), statestore.ErrTombstoned
				}
			}
			rsp.mu.RUnlock()

			// Phantom claim recovery: claim points to a missing (non-deleted)
			// record, so create under existRunID.
			if existRunID != id.RunID {
				id.RunID = existRunID
				s.Metadata.ID.RunID = existRunID
				hint = existHint
			}
			if existing.expiresAtMS > 0 && existing.expiresAtMS != idemExpiresAtMS && len(metaAux) >= 8 {
				// Update the trailing 8-byte auxBitIdemExpiresAtMS timestamp in place
				// (exact same length so inline/spill layout is unchanged).
				idemExpiresAtMS = existing.expiresAtMS
				binary.LittleEndian.PutUint64(metaAux[len(metaAux)-8:], uint64(idemExpiresAtMS))
			}
			claimed[i] = true
		}
		if retryLoop {
			continue
		}

		// Pure-RAM Bloom pre-check (~5 ns, 0 disk I/O) under stripe locks;
		// drop locks ONLY on the ~0.8% FPR or true old-key hit.
		if rc == nil && e.auxSpill != nil && len(lockKeys) > 0 {
			spillGen := e.auxSpill.IdemGen()
			if spillGen != checkedSpillGen {
				needSpillCheck := -1
				for i, ik := range lockKeys {
					if !claimed[i] && !spilledClaim[i] && e.auxSpill.MayContainIdem(ik, nowMS) {
						needSpillCheck = i
						break
					}
				}
				if needSpillCheck >= 0 {
					lockedStripes.unlock()
					for i := needSpillCheck; i < len(lockKeys); i++ {
						if claimed[i] || spilledClaim[i] {
							continue
						}
						ik := lockKeys[i]
						if !e.auxSpill.MayContainIdem(ik, nowMS) {
							continue
						}
						spilled, foundSpill, lErr := e.auxSpill.LookupIdem(ik, nowMS)
						if lErr != nil {
							return statev2.State{}, lErr
						}
						if !foundSpill {
							continue
						}
						if spilled.IsTombstone {
							return tombstoneState(s.Metadata, spilled.RunID), statestore.ErrTombstoned
						}
						existRunID := spilled.RunID
						existHint := uint32(e.index.SprigFor(existRunID))
						rsp, rbi, rok := e.index.tryRLockSprig(existRunID)
						if !rok {
							return statev2.State{}, ErrEngineClosed
						}
						_, ent, found := rsp.findLocked(rbi, existRunID)
						if found {
							if ent.IsLive() {
								if ent.TierState == TierHot || (ent.TierState == TierFlushing && ent.ColdLoc == 0) {
									st, err := e.buildStateForEntryLocked(ent, existHint)
									rsp.mu.RUnlock()
									if err != nil {
										return statev2.State{}, err
									}
									return st, statestore.ErrAlreadyExists
								}
								rsp.mu.RUnlock()
								st, err := e.loadStateUnlocked(existRunID, existHint)
								if err != nil {
									if errors.Is(err, statestore.ErrNotFound) {
										retryLoop = true
										break
									}
									return statev2.State{}, err
								}
								return st, statestore.ErrAlreadyExists
							}
							if ent.TierState == TierTombstone {
								rsp.mu.RUnlock()
								return tombstoneState(s.Metadata, existRunID), statestore.ErrTombstoned
							}
						}
						rsp.mu.RUnlock()

						if existRunID != id.RunID {
							id.RunID = existRunID
							s.Metadata.ID.RunID = existRunID
							hint = existHint
						}
						if spilled.ExpiresAtMS > 0 && spilled.ExpiresAtMS != idemExpiresAtMS && len(metaAux) >= 8 {
							idemExpiresAtMS = spilled.ExpiresAtMS
							binary.LittleEndian.PutUint64(metaAux[len(metaAux)-8:], uint64(idemExpiresAtMS))
						}
						spilledClaim[i] = true
					}
					if !retryLoop {
						checkedSpillGen = spillGen
					}
					continue
				}
			}
		}

		var ok bool
		sp, bi, ok = e.index.tryLockSprig(id.RunID)
		if !ok {
			lockedStripes.unlock()
			return statev2.State{}, ErrEngineClosed
		}

		reuseSlot = NilSlot
		if existingSlot, existingEnt, found := sp.findLocked(bi, id.RunID); found {
			if rc == nil && (e.commitWaitEnabled.Load() || e.commitTrackingEnabled.Load()) {
				inFlight := sp.syncMeta[existingSlot].InFlightLSN
				if inFlight > e.committedLSN.Load() {
					sp.mu.Unlock()
					lockedStripes.unlock()
					e.lifecycleMu.RUnlock(lockStripe)
					err := e.waitCommittedLSN(ctx, inFlight)
					e.lifecycleMu.RLock(lockStripe)
					if err != nil {
						return statev2.State{}, err
					}
					if e.closed.Load() {
						return statev2.State{}, ErrEngineClosed
					}
					if e.fenced.Load() {
						return statev2.State{}, ErrFenced
					}
					continue
				}
			}
			if existingEnt.IsLive() {
				if existingEnt.TierState == TierHot || (existingEnt.TierState == TierFlushing && existingEnt.ColdLoc == 0) {
					st, err := e.buildStateForEntryLocked(existingEnt, hint)
					sp.mu.Unlock()
					lockedStripes.unlock()
					if err != nil {
						return statev2.State{}, err
					}
					return st, statestore.ErrAlreadyExists
				}
				sp.mu.Unlock()
				lockedStripes.unlock()
				st, err := e.loadStateUnlocked(id.RunID, hint)
				if err != nil {
					if errors.Is(err, statestore.ErrNotFound) {
						continue
					}
					return statev2.State{}, err
				}
				return st, statestore.ErrAlreadyExists
			}
			if existingEnt.TierState == TierTombstone {
				if rc == nil && e.userCanReclaimTomb != nil && !e.userCanReclaimTomb(existingSlot, existingEnt) {
					sp.mu.Unlock()
					lockedStripes.unlock()
					return tombstoneState(s.Metadata, id.RunID), statestore.ErrTombstoned
				}
				reuseSlot = existingSlot
			}
		}

		// Ensure hot idemStore stripe capacity across all unclaimed local keys
		// BEFORE allocating slab chunks; spill oldest 50% on-demand if auxSpill is configured.
		if rc == nil && len(lockKeys) > 0 {
			fullStripeIdx := -1
			for i, ik := range lockKeys {
				if claimed[i] || spilledClaim[i] {
					continue
				}
				si := auxStripeIndex(ik)
				alreadyChecked := false
				for j := 0; j < i; j++ {
					if !claimed[j] && !spilledClaim[j] && auxStripeIndex(lockKeys[j]) == si {
						alreadyChecked = true
						break
					}
				}
				if alreadyChecked {
					continue
				}
				needCount := 1
				for j := i + 1; j < len(lockKeys); j++ {
					if !claimed[j] && !spilledClaim[j] && auxStripeIndex(lockKeys[j]) == si {
						needCount++
					}
				}
				if !e.idem.stripes[si].hasFreeSlotLocked(needCount, nowMS) {
					fullStripeIdx = si
					break
				}
			}
			if fullStripeIdx >= 0 {
				sp.mu.Unlock()
				lockedStripes.unlock()
				if e.auxSpill != nil {
					spilledN, spillErr := e.spillIdemStripeIfConfigured(fullStripeIdx)
					if spillErr != nil {
						return statev2.State{}, spillErr
					}
					if spilledN > 0 {
						continue
					}
				}
				e.idem.rejectedFull.Add(1)
				return statev2.State{}, ErrIdemFull
			}
		}
		break
	}

	slot := NilSlot
	if reuseSlot == NilSlot {
		slot, err = sp.allocSlotLocked(nowSec, e.index.tombstoneTTLSec)
		if err != nil {
			sp.mu.Unlock()
			lockedStripes.unlock()
			return statev2.State{}, err
		}
	}

	// Build off-heap HeadChunk and any needed linked chunks.
	headH, headChunk, err := e.alloc.AllocClassHint(0, hint)
	if err != nil {
		if reuseSlot == NilSlot {
			sp.entries[slot] = RunIndexEntry{NextSlot: sp.freeHead}
			sp.freeHead = slot
		}
		sp.mu.Unlock()
		lockedStripes.unlock()
		return statev2.State{}, err
	}

	hdr := hotRunHeader{
		RunID:           id.RunID,
		FunctionID:      id.FunctionID,
		AppID:           id.Tenant.AppID,
		EnvID:           id.Tenant.EnvID,
		AccountID:       id.Tenant.AccountID,
		FunctionVersion: int64(s.Metadata.Config.FunctionVersion),
		RequestVersion:  int64(s.Metadata.Config.RequestVersion),
		MetadataSize:    int64(s.Metadata.Metrics.MetadataSize),
		EventSize:       uint32(eventSize),
		StateSize:       uint32(stateSize),
		StepCount:       uint32(len(steps)),
	}
	if s.Metadata.Config.HasAI {
		hdr.Flags |= hdrFlagHasAI
	}
	if s.Metadata.Config.ForceStepPlan {
		hdr.Flags |= hdrFlagForceStepPlan
	}
	if !s.Metadata.Config.StartedAt.IsZero() {
		hdr.StartedAtMS = s.Metadata.Config.StartedAt.UnixMilli()
		hdr.Flags |= hdrFlagStartedAtSet
	}
	if !s.Metadata.Config.ScheduledAt.IsZero() {
		hdr.ScheduledAtMS = s.Metadata.Config.ScheduledAt.UnixMilli()
		hdr.Flags |= hdrFlagScheduledAtSet
	}

	cleanupOnErr := func() {
		hdr.encode(headChunk)
		freeRunChunks(e.alloc, headH, hint)
		if reuseSlot == NilSlot {
			sp.entries[slot] = RunIndexEntry{NextSlot: sp.freeHead}
			sp.freeHead = slot
		}
		sp.mu.Unlock()
		lockedStripes.unlock()
	}

	// Store immutable MetaAux and Events inline inside HeadChunk when they fit.
	inlineOff := hotRunHeaderSize
	if len(metaAux) > 0 {
		if len(metaAux) <= headChunkInlineCap {
			copy(headChunk[inlineOff:inlineOff+len(metaAux)], metaAux)
			hdr.InlineMetaAuxLen = uint16(len(metaAux))
			inlineOff += len(metaAux)
		} else {
			mh, err := writeBlobChain(e.alloc, metaAux, hint)
			if err != nil {
				cleanupOnErr()
				return statev2.State{}, err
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
			eh, err := writeBlobChain(e.alloc, spilledEvents, hint)
			if err != nil {
				cleanupOnErr()
				return statev2.State{}, err
			}
			hdr.EventsHandle = eh
		}
	}

	if len(encodedStepInputs) > 0 {
		sih, err := writeBlobChain(e.alloc, encodedStepInputs, hint)
		if err != nil {
			cleanupOnErr()
			return statev2.State{}, err
		}
		hdr.StepInputsHandle = sih
	}

	// Store initial steps inline inside HeadChunk when they fit, promoting
	// seamlessly to external StepHead/StepDir/Stack chunks if they exceed inline bounds.
	for _, st := range steps {
		if err := e.appendStepAndStackLocked(headChunk, &hdr, st.id, st.raw, hint); err != nil {
			cleanupOnErr()
			return statev2.State{}, err
		}
	}

	hdr.encode(headChunk)

	// Reserve fail-closed local TTL key slots BEFORE publishing to RunIndex so
	// ErrIdemFull rolls back both the reserved slots and all slab chunks cleanly.
	var insertedStack [4]idemKey
	insertedKeys := insertedStack[:0]
	var insertedEntsStack [4]*idemEntry
	insertedEnts := insertedEntsStack[:0]
	rollbackIdem := func() {
		for _, k := range insertedKeys {
			e.idem.stripeForKey(k).deleteLocked(k)
		}
	}
	for i, ik := range lockKeys {
		if claimed[i] || spilledClaim[i] {
			continue
		}
		ent, putErr := e.idem.stripeForKey(ik).tryPutLocked(ik, id.RunID, false, nowMS)
		if putErr != nil {
			rollbackIdem()
			cleanupOnErr()
			return statev2.State{}, putErr
		}
		insertedKeys = append(insertedKeys, ik)
		insertedEnts = append(insertedEnts, ent)
	}

	var prevGen uint32
	if reuseSlot != NilSlot {
		prevGen = sp.entries[reuseSlot].Generation
	}
	newGen := e.nextGenAboveColdTombstones(rc, id.RunID, prevGen)

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			walEvents := spilledEvents
			if walEvents == nil && encodedEventsLen > 0 {
				walEvents, err = encodeEvents(evts)
				if err != nil {
					rollbackIdem()
					cleanupOnErr()
					return statev2.State{}, err
				}
			}
			var walSteps []walCreateStep
			if len(steps) > 0 {
				walSteps = make([]walCreateStep, len(steps))
				for i, st := range steps {
					walSteps[i] = walCreateStep{ID: st.id, Raw: st.raw}
				}
			}
			payload, encErr := encodeWALCreateRun(nowMS, id, &hdr, metaAux, walEvents, encodedStepInputs, walSteps, newGen)
			if encErr != nil {
				rollbackIdem()
				cleanupOnErr()
				return statev2.State{}, encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecCreateRun, payload)
			if err != nil {
				rollbackIdem()
				cleanupOnErr()
				return statev2.State{}, err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		rollbackIdem()
		cleanupOnErr()
		return statev2.State{}, ErrFenced
	}
	if walLSN > 0 {
		for _, ent := range insertedEnts {
			ent.walLSN = walLSN
		}
		for i, ik := range lockKeys {
			if claimed[i] {
				if existing := e.idem.stripeForKey(ik).getActiveLocked(ik, nowMS); existing != nil {
					existing.walLSN = walLSN
				}
			}
		}
	}

	entry := RunIndexEntry{
		RunID:          id.RunID,
		HotHandle:      uint64(headH),
		Generation:     newGen,
		StateSize:      hdr.StateSize,
		LastTouchSec:   nowSec,
		MetadataSize:   clampUint32Cache(hdr.MetadataSize),
		StepCount:      satUint16(hdr.StepCount),
		ReqVersion:     clampInt16Cache(hdr.RequestVersion),
		TierState:      TierHot,
		Flags:          indexFlagsFromHeader(&hdr),
		StartedAtDelta: startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0),
	}
	targetSlot := slot
	if reuseSlot != NilSlot {
		sp.unlinkTombstoneLocked(reuseSlot)
		ent := &sp.entries[reuseSlot]
		nextSlot := ent.NextSlot
		*ent = entry
		ent.NextSlot = nextSlot
		sp.syncMeta[reuseSlot] = SlotSyncMeta{FirstUnflushedLSN: walLSN, LastMutLSN: walLSN}
		targetSlot = reuseSlot
	} else {
		sp.insertNewLocked(bi, slot, entry)
		if walLSN > 0 {
			sp.syncMeta[slot].FirstUnflushedLSN = walLSN
			sp.syncMeta[slot].LastMutLSN = walLSN
		}
	}
	e.recordInFlightLSNLocked(rc, sp, targetSlot, walLSN)
	sp.liveCount.Store(sp.liveCount.Load() + 1)

	// Release both sprig.mu and idemStripe locks BEFORE waiting on WAL Fdatasync
	// and constructing the returned statev2.State.
	sp.mu.Unlock()
	lockedStripes.unlock()

	if err := e.finishWAL(ctx, rc, walSA); err != nil {
		return statev2.State{}, err
	}

	md := cloneMetadata(s.Metadata)
	md.ID = id
	if hdr.Flags&hdrFlagStartedAtSet != 0 {
		md.Config.StartedAt = time.UnixMilli(hdr.StartedAtMS).UTC()
	} else {
		md.Config.StartedAt = time.Time{}
	}
	if hdr.Flags&hdrFlagScheduledAtSet != 0 {
		md.Config.ScheduledAt = time.UnixMilli(hdr.ScheduledAtMS).UTC()
	} else {
		md.Config.ScheduledAt = time.Time{}
	}
	md.Metrics = statev2.RunMetrics{
		StateSize:          int(hdr.StateSize),
		EventSize:          int(hdr.EventSize),
		StepCount:          int(hdr.StepCount),
		MetadataSize:       int(hdr.MetadataSize),
		MetadataSizeLoaded: int(hdr.MetadataSize),
	}
	if len(steps) == 0 {
		md.Stack = []string{}
	} else {
		stack := make([]string, len(steps))
		for i, st := range steps {
			stack[i] = st.id
		}
		md.Stack = stack
	}

	var mergedSteps map[string]json.RawMessage
	if len(stepInputs) == 0 && len(steps) == 0 {
		mergedSteps = map[string]json.RawMessage{}
	} else {
		mergedSteps = make(map[string]json.RawMessage, len(stepInputs)+len(steps))
		for k, rawIn := range stepInputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			mergedSteps[k] = wrapped
		}
		for _, st := range steps {
			mergedSteps[st.id] = st.raw
		}
	}

	return statev2.State{
		Metadata: md,
		Events:   evts,
		Steps:    mergedSteps,
	}, nil
}

// Delete removes a live run, tombstones its RunIndex slot and idempotency
// entries, and reclaims all off-heap chunks.
//
// Intentional differences from legacy multi-key Redis:
//   - Guards idempotency tombstoning with runID equality so deleting an old run
//     whose >24h key was reused never tombstones the newer run's key.
//   - Tombstones prior idempotency keys retained across Migrate key changes and
//     records a 24h deleted-run marker so deleted runs cannot be resurrected
//     after RunIndex's 5-minute tombstone retention window expires.
func (e *Engine) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	return e.deleteInternal(ctx, id, opts, nil)
}

// DeleteWithInfo behaves identically to Delete while directly returning the
// deleted run's idempotency tombstone metadata (primary IdemKey plus any
// PrevIdemKeys) in O(1) without scanning the recent-delete ring.
func (e *Engine) DeleteWithInfo(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) ([]DeletedTombstoneInfo, error) {
	var out []DeletedTombstoneInfo
	if err := e.deleteInternal(ctx, id, opts, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (e *Engine) deleteInternal(ctx context.Context, id statev2.ID, opts []statev2.DeleteOption, outInfo *[]DeletedTombstoneInfo) error {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		e.inFlightMutations.Add(1)
		defer e.endPrimaryMutation(e.clock.MonoNow())
	}
	dopts := statev2.ApplyDeleteOpts(opts)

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
		deletedGlobalKey      statestore.GlobalKeyRef
		deletedPrevGlobalKeys []statestore.GlobalKeyRef
		deletedIdemExp        int64
	)

	hint := uint32(e.index.SprigFor(id.RunID))
	holdLC := rc != nil && rc.holdLifecycle
	unlockLifecycle := func() {
		if !holdLC {
			e.lifecycleMu.RUnlock(hint)
		}
	}
	if !holdLC {
		e.lifecycleMu.RLock(hint)
	}
	if e.closed.Load() {
		unlockLifecycle()
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		unlockLifecycle()
		return ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	// Only invoke deferred reclaim hooks on live primary mutations; during WAL
	// replay/rebuild (rc != nil, where lifecycleMu.LockAll may be held), free
	// detached hot handles directly to prevent re-entrant RLock self-deadlock.
	hasHook = rc == nil && e.hasReclaimHook()

	var walCkptLocked bool
	unlockWalCkpt := func() {
		if walCkptLocked {
			e.walCkptMu.RUnlock()
			walCkptLocked = false
		}
	}

	for {
		// Step 1: fast peek under sprig RLock to determine target idempotency stripes.
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			unlockLifecycle()
			return ErrEngineClosed
		}
		_, ent, found := sp.findLocked(bi, id.RunID)
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			break
		}
		if ent.TierState == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.RUnlock()
			e.waitFlushEpoch(epoch)
			continue
		}

		var (
			peekInfo    runIdemInfo
			peekColdLoc cold.ColdLoc
			err         error
		)
		if ent.TierState == TierCold {
			peekColdLoc = cold.ColdLoc(ent.ColdLoc)
			sp.mu.RUnlock()
			peekInfo, err = e.extractIdemInfoFromCold(peekColdLoc)
			if err != nil {
				if errors.Is(err, cold.ErrInvalidColdLoc) {
					continue
				}
				unlockLifecycle()
				return err
			}
		} else {
			peekInfo, err = e.extractIdemInfoForEntryLocked(ent, id, hint)
			sp.mu.RUnlock()
			if err != nil {
				unlockLifecycle()
				return err
			}
		}

		// Step 1b: if auxSpill is configured, pre-check off-lock whether any
		// local or prior key was previously spilled to NVMe so Delete can
		// shadow it with a tombstone without blocking under locks.
		var (
			spilledLocalOwned map[idemKey]int64
			spilledLocalOther map[idemKey]struct{}
			spilledPrevOther  map[idemKey]struct{}
			spillGen          uint64
		)
		if rc == nil && e.auxSpill != nil {
			spillGen = e.auxSpill.IdemGen()
			for _, lk := range peekInfo.localKeys {
				ik := idemKey(lk)
				if e.auxSpill.MayContainIdem(ik, nowMS) {
					spEnt, foundSpill, lErr := e.auxSpill.LookupIdem(ik, nowMS)
					if lErr != nil {
						unlockLifecycle()
						return lErr
					}
					if foundSpill {
						if spEnt.RunID == id.RunID {
							if spilledLocalOwned == nil {
								spilledLocalOwned = make(map[idemKey]int64, len(peekInfo.localKeys))
							}
							spilledLocalOwned[ik] = spEnt.ExpiresAtMS
						} else {
							if spilledLocalOther == nil {
								spilledLocalOther = make(map[idemKey]struct{}, len(peekInfo.localKeys))
							}
							spilledLocalOther[ik] = struct{}{}
						}
					}
				}
			}
			for _, pk := range peekInfo.prevLocalKeys {
				pik := idemKey(pk)
				if e.auxSpill.MayContainIdem(pik, nowMS) {
					spEnt, foundSpill, lErr := e.auxSpill.LookupIdem(pik, nowMS)
					if lErr != nil {
						unlockLifecycle()
						return lErr
					}
					if foundSpill && spEnt.RunID != id.RunID {
						if spilledPrevOther == nil {
							spilledPrevOther = make(map[idemKey]struct{}, len(peekInfo.prevLocalKeys))
						}
						spilledPrevOther[pik] = struct{}{}
					}
				}
			}
		}

		// Step 2: acquire canonical lock order walCkptMu.RLock -> sorted
		// idemStripes (ascending index) -> sprig.mu so RunIndex tombstoning,
		// WAL staging, and key tombstoning are 100% atomic with respect to
		// Migrate and ReclaimWAL.
		var keyStack [8]idemKey
		lockKeys := keyStack[:0]
		for _, lk := range peekInfo.localKeys {
			lockKeys = append(lockKeys, idemKey(lk))
		}
		for _, pk := range peekInfo.prevLocalKeys {
			lockKeys = append(lockKeys, idemKey(pk))
		}

		if e.wal != nil && rc == nil {
			e.walCkptMu.RLock()
			walCkptLocked = true
		}
		lockedStripes := e.idem.lockStripesSorted(lockKeys)
		sp, bi, ok = e.index.tryLockSprig(id.RunID)
		if !ok {
			lockedStripes.unlock()
			unlockWalCkpt()
			unlockLifecycle()
			return ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if !found || !ent.IsLive() {
			sp.mu.Unlock()
			lockedStripes.unlock()
			unlockWalCkpt()
			break
		}
		if ent.TierState == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			lockedStripes.unlock()
			unlockWalCkpt()
			e.waitFlushEpoch(epoch)
			continue
		}

		var curInfo runIdemInfo
		if ent.TierState == TierCold {
			if cold.ColdLoc(ent.ColdLoc) != peekColdLoc {
				sp.mu.Unlock()
				lockedStripes.unlock()
				unlockWalCkpt()
				continue
			}
			curInfo = peekInfo
		} else {
			curInfo, err = e.extractIdemInfoForEntryLocked(ent, id, hint)
			if err != nil {
				sp.mu.Unlock()
				lockedStripes.unlock()
				unlockWalCkpt()
				unlockLifecycle()
				return err
			}
			if !runIdemInfoKeysEqual(curInfo, peekInfo) {
				// Concurrent Migrate changed key metadata; re-acquire the
				// matching stripes in canonical order.
				sp.mu.Unlock()
				lockedStripes.unlock()
				unlockWalCkpt()
				continue
			}
		}

		// tombs lists every tombstone this Delete writes, with its final expiry.
		// RecDeleteRun carries the same list, so replay writes the same keys
		// with the same expiries instead of deciding again against another table.
		var tombStack [8]walDeleteTomb
		tombs := tombStack[:0]
		localOwnedByOther := false
		prevTombAdded := false
		if rc == nil {
			if e.auxSpill != nil && e.auxSpill.IdemGen() != spillGen {
				needSpillRetry := false
				for _, lk := range curInfo.localKeys {
					ik := idemKey(lk)
					if e.idem.stripeForKey(ik).getActiveLocked(ik, nowMS) == nil {
						_, owned := spilledLocalOwned[ik]
						_, other := spilledLocalOther[ik]
						if !owned && !other {
							needSpillRetry = true
							break
						}
					}
				}
				if !needSpillRetry {
					for _, pk := range curInfo.prevLocalKeys {
						pik := idemKey(pk)
						if e.idem.stripeForKey(pik).getActiveLocked(pik, nowMS) == nil {
							if _, other := spilledPrevOther[pik]; !other {
								needSpillRetry = true
								break
							}
						}
					}
				}
				if needSpillRetry {
					sp.mu.Unlock()
					lockedStripes.unlock()
					unlockWalCkpt()
					continue
				}
			}

			for _, lk := range curInfo.localKeys {
				ik := idemKey(lk)
				hotIK := e.idem.stripeForKey(ik).getActiveLocked(ik, nowMS)
				spilledExp, isSpilledOwned := spilledLocalOwned[ik]
				_, isSpilledOther := spilledLocalOther[ik]
				switch {
				case hotIK != nil:
					if hotIK.runID == id.RunID {
						tombs = append(tombs, walDeleteTomb{
							Key:         ik,
							ExpiresAtMS: hotIK.expiresAtMS,
						})
					} else {
						localOwnedByOther = true
					}
				case isSpilledOwned:
					tombs = append(tombs, walDeleteTomb{
						Key:         ik,
						ExpiresAtMS: spilledExp,
					})
				case curInfo.isMigrated && !isSpilledOther:
					tombs = append(tombs, walDeleteTomb{
						Key:         ik,
						ExpiresAtMS: nowMS + e.keyTTL.Milliseconds(),
					})
				case isSpilledOther:
					localOwnedByOther = true
				}
			}

			prevExpMS := curInfo.idemExpiresAtMS
			if prevExpMS <= 0 {
				prevExpMS = nowMS + e.keyTTL.Milliseconds()
			}
			if nowMS < prevExpMS {
				for _, pk := range curInfo.prevLocalKeys {
					pik := idemKey(pk)
					expMS := prevExpMS
					if cur := e.idem.stripeForKey(pik).getActiveLocked(pik, nowMS); cur != nil {
						if cur.runID != id.RunID {
							continue
						}
						expMS = min(expMS, cur.expiresAtMS)
					} else if _, other := spilledPrevOther[pik]; other {
						continue
					}
					tombs = append(tombs, walDeleteTomb{
						Key:         pik,
						ExpiresAtMS: expMS,
					})
					prevTombAdded = true
				}
			}

			// Pre-verify off-heap idemStore capacity across all target stripes
			// BEFORE staging WAL or mutating RunIndex so Delete fails closed with
			// ErrIdemFull atomically (or spills on-demand when auxSpill is configured).
			var needKeyStack [8]idemKey
			needKeys := needKeyStack[:0]
			for _, tb := range tombs {
				if e.idem.stripeForKey(tb.Key).getActiveLocked(tb.Key, nowMS) == nil {
					needKeys = append(needKeys, tb.Key)
				}
			}
			fullStripeIdx := -1
			for i, nk := range needKeys {
				si := auxStripeIndex(nk)
				alreadyChecked := false
				for j := 0; j < i; j++ {
					if auxStripeIndex(needKeys[j]) == si {
						alreadyChecked = true
						break
					}
				}
				if alreadyChecked {
					continue
				}
				needCount := 1
				for j := i + 1; j < len(needKeys); j++ {
					if auxStripeIndex(needKeys[j]) == si {
						needCount++
					}
				}
				if !e.idem.stripes[si].hasFreeSlotLocked(needCount, nowMS) {
					fullStripeIdx = si
					break
				}
			}
			if fullStripeIdx >= 0 {
				sp.mu.Unlock()
				lockedStripes.unlock()
				unlockWalCkpt()
				if e.auxSpill != nil {
					spilledN, spillErr := e.spillIdemStripeIfConfigured(fullStripeIdx)
					if spillErr != nil {
						unlockLifecycle()
						return spillErr
					}
					if spilledN > 0 {
						continue
					}
				}
				e.idem.rejectedFull.Add(1)
				unlockLifecycle()
				return ErrIdemFull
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

		deletedGlobalKey = statestore.GlobalKeyRef{}
		if curInfo.globalKey != nil && !localOwnedByOther {
			deletedGlobalKey = *curInfo.globalKey
		}
		deletedPrevGlobalKeys = nil
		if prevTombAdded && len(curInfo.prevGlobalKeys) > 0 {
			deletedPrevGlobalKeys = curInfo.prevGlobalKeys
		}
		deletedIdemExp = curInfo.idemExpiresAtMS
		if deletedIdemExp <= 0 && len(tombs) > 0 {
			deletedIdemExp = tombs[0].ExpiresAtMS
		}
		if deletedIdemExp <= 0 {
			deletedIdemExp = nowMS + e.keyTTL.Milliseconds()
		}

		if e.wal != nil || rc != nil {
			if rc != nil {
				delLSN = rc.lsn
			} else {
				payload := encodeWALDeleteRun(nowMS, id, dopts.IsMigration, nextGen, tombs, deletedGlobalKey, deletedIdemExp, deletedPrevGlobalKeys)
				walSA, err = e.stageWAL(rc, id.RunID, wal.RecDeleteRun, payload)
				if err != nil {
					sp.mu.Unlock()
					lockedStripes.unlock()
					unlockWalCkpt()
					unlockLifecycle()
					return err
				}
				delLSN = walSA.LSN()
			}
		} else if rc == nil && e.fenced.Load() {
			sp.mu.Unlock()
			lockedStripes.unlock()
			unlockWalCkpt()
			unlockLifecycle()
			return ErrFenced
		}

		oldColdLoc = cold.ColdLoc(ent.ColdLoc)
		coldDelVer = max(nextGen, sp.syncMeta[slot].coldBlockVer(), ent.Generation)
		oldHandle = sp.markTombstoneWithGenLocked(slot, nowSec, nextGen)
		gen = nextGen
		ent.ColdLoc = 0
		// FirstUnflushedLSN stays on the tombstone.  until DeleteLSN commits,
		// the WAL from FirstUnflushedLSN is the only durable copy of the run's
		// committed hot state, and a truncate of the Delete record needs it.
		sp.syncMeta[slot].DeleteLSN = delLSN
		if delLSN > sp.syncMeta[slot].LastMutLSN {
			sp.syncMeta[slot].LastMutLSN = delLSN
		}
		e.recordInFlightLSNLocked(rc, sp, slot, delLSN)
		if !oldColdLoc.IsZero() && e.cold != nil {
			// coldTombPending pins DeleteLSN in checkpointLSNUnlocked until
			// cold.DeleteRun completes and transitions to coldTombRecorded.
			// Recording the unpersisted cold delete before releasing sp.mu
			// keeps DefragStep from dropping the old cold record if a
			// concurrent Create reuses the tombstone slot and overwrites
			// syncMeta before the Delete WAL record is durable.
			sp.syncMeta[slot].setColdTombState(coldTombPending)
			sp.syncMeta[slot].setColdBlockVer(coldDelVer)
			e.recordUnpersistedColdDelete(id.RunID, delLSN, coldDelVer)
			inFlightColdDel = true
			e.inFlightColdDeletes.Add(1)
		}

		// Apply all idempotency tombstones atomically under lockedStripes -> sp.mu.
		// Capacity was pre-verified above, so these writes cannot fail with ErrIdemFull.
		// During WAL replay, applyWALRecord applies the exact RecDeleteRun tombstones
		// immediately via restoreDeleteTombstones.
		if rc == nil {
			e.recordRunAgeAtDelete(id.RunID, nowMS)
			for _, tb := range tombs {
				_, _ = e.idem.ensureTombstoneKeyWithExpAndLSNLocked(e.idem.stripeForKey(tb.Key), tb.Key, id.RunID, tb.ExpiresAtMS, nowMS, delLSN)
			}
		}
		wasLive = true
		sp.mu.Unlock()
		lockedStripes.unlock()
		break
	}

	unlockWalCkpt()

	var delInfo DeletedTombstoneInfo
	if wasLive && rc == nil && !dopts.IsMigration {
		delInfo = DeletedTombstoneInfo{
			RunID:          id.RunID,
			GlobalKey:      deletedGlobalKey,
			PrevGlobalKeys: deletedPrevGlobalKeys,
			ExpiresAtMS:    deletedIdemExp,
			DeletedAtMS:    nowMS,
		}
		e.recordRecentDeletedTombstone(delInfo)
	}

	// Wait for WAL durability and replication completely off sprig, idem, and checkpoint locks.
	waitErr := e.finishWAL(ctx, rc, walSA)

	// Free immediately under lifecycleMu.RLock when no deferred reclaim hook is installed.
	if wasLive && oldHandle != InvalidHandle && !hasHook {
		freeRunChunks(e.alloc, oldHandle, hint)
	}

	var (
		coldDelErr error
		waitTombs  bool
	)
	if wasLive && !oldColdLoc.IsZero() && e.cold != nil {
		// Any non-nil error from finishWAL wraps ErrMutationOutcomeUnknown
		// because the Delete record was already staged to the WAL and may still
		// commit later. Keep the cold store untouched until delLSN commits (or
		// is truncated on rebuild), then let queueCommittedColdDeletesLocked
		// record the cold tombstone and clear coldTombPending.
		ambiguousWaitErr := waitErr != nil && !e.closed.Load() &&
			(errors.Is(waitErr, ErrMutationOutcomeUnknown) ||
				errors.Is(waitErr, context.Canceled) ||
				errors.Is(waitErr, context.DeadlineExceeded))
		localReplay := rc != nil && rc.skipTombFlush
		deferUntilCommit := (waitErr == nil && localReplay && e.commitTrackingEnabled.Load() && delLSN > e.committedLSN.Load()) ||
			(ambiguousWaitErr && (e.fenced.Load() || (e.commitTrackingEnabled.Load() && delLSN > e.committedLSN.Load()) || delLSN > e.shardDurableLSN()))
		switch {
		case deferUntilCommit:
			e.deferColdDeleteUntilCommit(id.RunID, coldDelVer, oldColdLoc, delLSN)
		case waitErr == nil || ambiguousWaitErr:
			var flushed []cold.TombstoneEntry
			_, flushed, coldDelErr = e.cold.DeleteRunWithLSN(id.RunID, coldDelVer, oldColdLoc, delLSN)
			if len(flushed) > 0 {
				if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
					advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
				}
			}
			if coldDelErr != nil {
				// Keep the WAL pin and queue for retry via
				// queueCommittedColdDeletesLocked so coldTombPending never
				// wedges WAL reclamation or tombstone slot reuse.
				e.deferColdDeleteUntilCommit(id.RunID, coldDelVer, oldColdLoc, delLSN)
			} else {
				e.markQueuedColdDelete(id.RunID, coldDelVer)
				if sp, bi, ok := e.index.tryLockSprig(id.RunID); ok {
					if slot, ent, found := sp.findLocked(bi, id.RunID); found && ent.TierState == TierTombstone &&
						(sp.syncMeta[slot].DeleteLSN == delLSN || ent.Generation == gen) {
						sp.syncMeta[slot].setColdTombState(coldTombRecorded)
					}
					sp.mu.Unlock()
				}
				if waitErr == nil {
					waitTombs, coldDelErr = e.queuedColdTombstone(rc)
				}
			}
		default:
			// Definitive failure (or closed engine): release the WAL pin and
			// clear coldTombPending so reclamation and slot reuse never wedge.
			e.clearUnpersistedColdDelete(id.RunID, coldDelVer, delLSN)
			if sp, bi, ok := e.index.tryLockSprig(id.RunID); ok {
				if slot, ent, found := sp.findLocked(bi, id.RunID); found && ent.TierState == TierTombstone &&
					(sp.syncMeta[slot].DeleteLSN == delLSN || ent.Generation == gen) {
					sp.syncMeta[slot].setColdTombState(0)
				}
				sp.mu.Unlock()
			}
		}
	}
	if inFlightColdDel {
		e.inFlightColdDeletes.Add(-1)
		e.notifyColdDeleteDone()
	}
	origAlloc := e.alloc
	unlockLifecycle()
	if waitTombs {
		e.waitTombFlushPass()
	}

	if wasLive && oldHandle != InvalidHandle && hasHook {
		e.invokeReclaimHook(origAlloc, hint, id.RunID, gen, delLSN, oldHandle)
	}
	if waitErr != nil {
		return waitErr
	}
	if coldDelErr != nil {
		return coldDelErr
	}
	if outInfo != nil && wasLive && rc == nil && !dopts.IsMigration {
		*outInfo = append(*outInfo, delInfo)
	}
	return nil
}

func (e *Engine) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	stripe := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return false, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return false, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, stripe, sp, slot, found); err != nil {
			return false, err
		} else if waited {
			continue
		}
		live := found && ent.IsLive()
		sp.mu.RUnlock()
		return live, nil
	}
}

// LookupLocalKey queries the local TTL key store (hot RAM and optional NVMe
// spill store) for key with committed-only visibility.
func (e *Engine) LookupLocalKey(ctx context.Context, key statestore.Key128) (statestore.TTLKeyResult, error) {
	stripe := uint32(auxStripeIndex(key))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return statestore.TTLKeyResult{}, ErrEngineClosed
	}
	ik := idemKey(key)
	for {
		if e.commitTrackingEnabled.Load() && e.fenced.Load() {
			return statestore.TTLKeyResult{}, ErrFenced
		}
		nowMS := e.nowMS()
		if runID, isTomb, expMS, walLSN, found := e.idem.lookupKeyWithLSN(ik, nowMS); found {
			if (e.commitWaitEnabled.Load() || e.commitTrackingEnabled.Load()) && walLSN > e.committedLSN.Load() {
				e.lifecycleMu.RUnlock(stripe)
				err := e.waitCommittedLSN(ctx, walLSN)
				e.lifecycleMu.RLock(stripe)
				if err != nil {
					return statestore.TTLKeyResult{}, err
				}
				if e.closed.Load() {
					return statestore.TTLKeyResult{}, ErrEngineClosed
				}
				continue
			}
			status := statestore.TTLKeyExists
			if isTomb {
				status = statestore.TTLKeyTombstone
			}
			return statestore.TTLKeyResult{
				Status:      status,
				Value:       runID,
				ExpiresAtMS: expMS,
			}, nil
		}
		if e.auxSpill != nil && e.auxSpill.MayContainIdem(ik, nowMS) {
			spilled, found, err := e.auxSpill.LookupIdem(ik, nowMS)
			if err != nil {
				return statestore.TTLKeyResult{}, err
			}
			if found {
				status := statestore.TTLKeyExists
				if spilled.IsTombstone {
					status = statestore.TTLKeyTombstone
				}
				return statestore.TTLKeyResult{
					Status:      status,
					Value:       spilled.RunID,
					ExpiresAtMS: spilled.ExpiresAtMS,
				}, nil
			}
		}
		return statestore.TTLKeyResult{Status: statestore.TTLKeyNotFound}, nil
	}
}

// --- Metadata mutations ---

func (e *Engine) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		e.inFlightMutations.Add(1)
		defer e.endPrimaryMutation(e.clock.MonoNow())
	}
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
	if err != nil {
		return err
	}
	if !foundLive {
		return statestore.ErrNotFound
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
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecUpdateMeta, encodeWALUpdateMeta(nowMS, id, config))
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		sp.mu.Unlock()
		return ErrFenced
	}

	hdr.RequestVersion = int64(config.RequestVersion)
	if config.ForceStepPlan {
		hdr.Flags |= hdrFlagForceStepPlan
	} else {
		hdr.Flags &^= hdrFlagForceStepPlan
	}
	if hdr.Flags&hdrFlagStartedAtSet == 0 && !config.StartedAt.IsZero() {
		hdr.StartedAtMS = config.StartedAt.UnixMilli()
		hdr.Flags |= hdrFlagStartedAtSet
	}
	if config.HasAI {
		hdr.Flags |= hdrFlagHasAI
	}
	hdr.encode(headChunk)

	ent.ReqVersion = clampInt16Cache(hdr.RequestVersion)
	ent.Flags = indexFlagsFromHeader(&hdr)
	ent.StartedAtDelta = startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

// IncrementMetadataSize adjusts a live run's MetadataSize by delta (signed,
// allowing negative totals to match Redis HINCRBY semantics). Missing or
// deleted runs intentionally return statestore.ErrNotFound rather than creating
// an orphan metadata entry.
func (e *Engine) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
	if err != nil {
		return err
	}
	if !foundLive {
		return statestore.ErrNotFound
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
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecIncrementMetaSize, encodeWALIncrementMetaSize(nowMS, id, delta))
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		sp.mu.Unlock()
		return ErrFenced
	}

	hdr.MetadataSize += int64(delta)
	hdr.encode(headChunk)

	ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

// --- Steps & Pending ---

func (e *Engine) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte, metaSizeDelta int64) (bool, error) {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		e.inFlightMutations.Add(1)
		defer e.endPrimaryMutation(e.clock.MonoNow())
	}
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return false, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return false, ErrFenced
	}
	return e.saveStepLocked(ctx, id, stepID, data, metaSizeDelta, hint)
}

func (e *Engine) saveStepLocked(ctx context.Context, id statev2.ID, stepID string, data []byte, metaSizeDelta int64, hint uint32) (bool, error) {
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
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
		if err != nil {
			return false, err
		}
		if !foundLive {
			return false, statestore.ErrNotFound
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
				// Parity with saveResponse.lua:30-36 & sim.Oracle: idempotent match
				// MUST NOT mutate Pending.
				return hasPending, statestore.ErrIdempotentItem
			}
			return false, statestore.ErrDuplicateItem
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
					continue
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
						continue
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
				return hasPending, statestore.ErrIdempotentItem
			}
			return false, statestore.ErrDuplicateItem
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
			sp.mu.Unlock()
			return false, ErrChunkTooLarge
		}

		// Pre-validate/prepare Pending removal BEFORE staging WAL or mutating
		// the run so zero error returns can happen between stageWAL and waitWAL.
		prepPend, err := e.preparePendingRemovalLocked(headChunk, &hdr, hint, stepID)
		if err != nil {
			sp.mu.Unlock()
			return false, err
		}

		var (
			walLSN uint64
			walSA  stagedWAL
		)
		if e.wal != nil && rc == nil {
			// Stage step allocation BEFORE staging WAL so OOM never leaves a
			// phantom WAL record, and WAL failure rolls back DRAM cleanly.
			staged, err := e.stageStepAndStackLocked(headChunk, &hdr, stepID, data, hint)
			if err != nil {
				sp.mu.Unlock()
				return false, err
			}
			payload, encErr := encodeWALSaveStep(nowMS, id, stepID, data, metaSizeDelta)
			if encErr != nil {
				staged.rollback(e.alloc, &hdr, hint)
				sp.mu.Unlock()
				return false, encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecSaveStep, payload)
			if err != nil {
				staged.rollback(e.alloc, &hdr, hint)
				sp.mu.Unlock()
				return false, err
			}
			walLSN = walSA.LSN()
			staged.commit(e.alloc, hint)
		} else {
			if rc == nil && e.fenced.Load() {
				sp.mu.Unlock()
				return false, ErrFenced
			}
			if err := e.appendStepAndStackLocked(headChunk, &hdr, stepID, data, hint); err != nil {
				sp.mu.Unlock()
				return false, err
			}
			if rc != nil {
				walLSN = rc.lsn
			}
		}

		prepPend.commit(e.alloc, headChunk, &hdr, hint)

		hdr.StateSize = uint32(nextStateSize)
		hdr.StepCount++
		if metaSizeDelta > 0 {
			hdr.MetadataSize += metaSizeDelta
		}
		hdr.encode(headChunk)

		ent.StateSize = hdr.StateSize
		ent.StepCount = satUint16(hdr.StepCount)
		ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
		ent.PendingCount = satUint8(uint32(hdr.PendingCount))
		bumpGeneration(ent)
		ent.LastTouchSec = nowSec
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
			e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
		}
		hasPending := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA); err != nil {
			return false, err
		}
		return hasPending, nil
	}
}

func (e *Engine) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		e.inFlightMutations.Add(1)
		defer e.endPrimaryMutation(e.clock.MonoNow())
	}
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	encoded, count, err := encodePendingSet(pending)
	if err != nil {
		return err
	}

	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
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
		newPendingH, err = writeBlobChain(e.alloc, encoded, hint)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALSavePending(nowMS, id, pending)
			if encErr != nil {
				freeChunkChain(e.alloc, newPendingH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecSavePending, payload)
			if err != nil {
				freeChunkChain(e.alloc, newPendingH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		freeChunkChain(e.alloc, newPendingH, hint)
		sp.mu.Unlock()
		return ErrFenced
	}

	if count == 0 {
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = 0
		hdr.PendingCount = 0
	} else if !needExternal {
		// Store Pending inline at the tail of HeadChunk with zero slab allocations.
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
	hdr.encode(headChunk)

	ent.PendingCount = satUint8(uint32(count))
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

// Migrate atomically installs or replaces a record's full state snapshot.
//
// When overwriting a live record whose local TTL keys changed, prior owned keys
// are preserved in MetaAux.PrevLocalKeys / PrevGlobalKeys so both live dedup
// and subsequent Delete tombstoning work.
func (e *Engine) Migrate(ctx context.Context, s statev2.MigrateState, keys statestore.RecordKeys) error {
	return e.migrateInternal(ctx, s, keys, migrateIdem{})
}

// migrateIdem lists the opaque keys that the local TTL key table maps to a
// record as live entries when Migrate replaces the record.
type migrateIdem struct {
	prevLocalKeys  []statestore.Key128
	prevGlobalKeys []statestore.GlobalKeyRef
	hasLive        bool
	expiresAtMS    int64
}

func (m migrateIdem) hdrFlags() uint16 {
	var f uint16
	if m.hasLive {
		f |= hdrFlagHasLiveIdem
	}
	return f
}

func sameGlobalKey(a, b *statestore.GlobalKeyRef) bool {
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

func containsKey128(keys []statestore.Key128, target statestore.Key128) bool {
	for _, k := range keys {
		if k == target {
			return true
		}
	}
	return false
}

func containsGlobalKey(keys []statestore.GlobalKeyRef, target statestore.GlobalKeyRef) bool {
	for _, k := range keys {
		if k.Namespace == target.Namespace && k.Key == target.Key {
			return true
		}
	}
	return false
}

// migrateIdemKeys collects the unique local key digests to lock across newKeys
// and the record's existing metadata.
func migrateIdemKeys(info runIdemInfo, newLocalKeys []statestore.Key128, keyBuf []idemKey) []idemKey {
	keys := keyBuf[:0]
	add := func(k statestore.Key128) {
		ik := idemKey(k)
		for _, prev := range keys {
			if prev == ik {
				return
			}
		}
		keys = append(keys, ik)
	}
	for _, k := range newLocalKeys {
		add(k)
	}
	for _, k := range info.localKeys {
		add(k)
	}
	for _, k := range info.prevLocalKeys {
		add(k)
	}
	return keys
}

// migrateIdemLocked checks which candidate local keys currently map to runID
// as live entries. The caller must hold the stripes for every candidate key.
func (e *Engine) migrateIdemLocked(runID ulid.ULID, info runIdemInfo, newLocalKeys []statestore.Key128, newGlobalKey *statestore.GlobalKeyRef, nowMS int64) (migrateIdem, error) {
	var out migrateIdem
	owned := func(k statestore.Key128) (bool, error) {
		ik := idemKey(k)
		if ent := e.idem.stripeForKey(ik).getActiveLocked(ik, nowMS); ent != nil {
			if ent.runID != runID || ent.isTombstone {
				return false, nil
			}
			out.expiresAtMS = max(out.expiresAtMS, ent.expiresAtMS)
			return true, nil
		}
		if e.auxSpill == nil || !e.auxSpill.MayContainIdem(ik, nowMS) {
			return false, nil
		}
		spilled, found, err := e.auxSpill.LookupIdem(ik, nowMS)
		if err != nil || !found || spilled.RunID != runID || spilled.IsTombstone {
			return false, err
		}
		out.expiresAtMS = max(out.expiresAtMS, spilled.ExpiresAtMS)
		return true, nil
	}

	for _, k := range newLocalKeys {
		ok, err := owned(k)
		if err != nil {
			return migrateIdem{}, err
		}
		if ok {
			out.hasLive = true
		}
	}

	oldPrimaryOwned := false
	for _, k := range info.localKeys {
		if containsKey128(newLocalKeys, k) || containsKey128(out.prevLocalKeys, k) {
			continue
		}
		ok, err := owned(k)
		if err != nil {
			return migrateIdem{}, err
		}
		if ok {
			out.prevLocalKeys = append(out.prevLocalKeys, k)
			oldPrimaryOwned = true
		}
	}

	oldPrevOwned := false
	for _, k := range info.prevLocalKeys {
		if containsKey128(newLocalKeys, k) || containsKey128(out.prevLocalKeys, k) {
			continue
		}
		ok, err := owned(k)
		if err != nil {
			return migrateIdem{}, err
		}
		if ok {
			out.prevLocalKeys = append(out.prevLocalKeys, k)
			oldPrevOwned = true
		}
	}

	if oldPrimaryOwned && info.globalKey != nil && info.globalKey.Key != "" && !sameGlobalKey(info.globalKey, newGlobalKey) {
		out.prevGlobalKeys = append(out.prevGlobalKeys, *info.globalKey)
	}
	if oldPrevOwned {
		for _, pgk := range info.prevGlobalKeys {
			if pgk.Key == "" || sameGlobalKey(&pgk, newGlobalKey) || containsGlobalKey(out.prevGlobalKeys, pgk) {
				continue
			}
			out.prevGlobalKeys = append(out.prevGlobalKeys, pgk)
		}
	}
	return out, nil
}

// migrateInternal replaces a record's state. During WAL replay, idem comes from
// RecMigrateRun; otherwise Migrate reads it from the local key table.
func (e *Engine) migrateInternal(ctx context.Context, s statev2.MigrateState, keys statestore.RecordKeys, idem migrateIdem) error {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		e.inFlightMutations.Add(1)
		defer e.endPrimaryMutation(e.clock.MonoNow())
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

	id := s.Metadata.ID
	hint := uint32(e.index.SprigFor(id.RunID))
	holdLC := rc != nil && rc.holdLifecycle
	if !holdLC {
		e.lifecycleMu.RLock(hint)
	}
	if e.closed.Load() {
		if !holdLC {
			e.lifecycleMu.RUnlock(hint)
		}
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		if !holdLC {
			e.lifecycleMu.RUnlock(hint)
		}
		return ErrFenced
	}
	var walCkptLocked bool
	lockWalCkpt := func() {
		if rc == nil && e.wal != nil && !walCkptLocked {
			e.walCkptMu.RLock()
			walCkptLocked = true
		}
	}
	unlockWalCkpt := func() {
		if walCkptLocked {
			e.walCkptMu.RUnlock()
			walCkptLocked = false
		}
	}
	unlockMigrate := func() {
		unlockWalCkpt()
		if !holdLC {
			e.lifecycleMu.RUnlock(hint)
		}
	}
	// Only invoke deferred reclaim hooks on live primary mutations; during WAL
	// replay/rebuild (rc != nil, where lifecycleMu.LockAll may be held), free
	// detached hot handles directly to prevent re-entrant RLock self-deadlock.
	hasHook = rc == nil && e.hasReclaimHook()
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	evts, normEventSize, err := normalizeEvents(s.Events)
	if err != nil {
		unlockMigrate()
		return fmt.Errorf("engine: normalize migrate events: %w", err)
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
	var encodedStepInputs []byte
	if len(s.StepInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(s.StepInputs)
		if err != nil {
			unlockMigrate()
			return err
		}
	}
	var encodedPending []byte
	var pendingCount int
	if len(s.PendingSteps) > 0 {
		encodedPending, pendingCount, err = encodePendingSet(s.PendingSteps)
		if err != nil {
			unlockMigrate()
			return err
		}
	}

	// Preserve non-zero migrated metrics, falling back to computed values only
	// when zero and data is non-empty (matching sim.Oracle.Migrate).
	computedStateSize := int64(normEventSize)
	for k, v := range s.StepInputs {
		if _, hasOut := s.Steps[k]; !hasOut {
			computedStateSize += int64(len(v))
		}
	}
	for _, v := range s.Steps {
		computedStateSize += int64(len(v))
	}

	eventSize := int64(s.Metadata.Metrics.EventSize)
	if eventSize == 0 && len(evts) > 0 {
		eventSize = int64(normEventSize)
	}
	stepCount := int64(s.Metadata.Metrics.StepCount)
	if stepCount == 0 && len(s.Steps) > 0 {
		stepCount = int64(len(s.Steps))
	}
	stateSize := int64(s.Metadata.Metrics.StateSize)
	if stateSize == 0 && (len(evts) > 0 || len(s.Steps) > 0 || len(s.StepInputs) > 0) {
		stateSize = computedStateSize
	}
	if eventSize < 0 || eventSize > math.MaxUint32 ||
		stepCount < 0 || stepCount > math.MaxUint32 ||
		stateSize < 0 || stateSize > math.MaxUint32 {
		unlockMigrate()
		return fmt.Errorf("engine: migrate metrics out of uint32 bounds")
	}

	// The keys that can map to the record come from its current metadata. The
	// sprig check below peeks again when a concurrent operation changed it.
	var newLocalKeyBuf [4]statestore.Key128
	newLocalKeys := dedupLocalKeys(newLocalKeyBuf[:0], keys.LocalKeys)
	var (
		info          runIdemInfo
		isLive        bool
		peekedColdLoc cold.ColdLoc
	)
	peekRun := func() error {
		info, isLive, peekedColdLoc = runIdemInfo{}, false, 0
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return ErrEngineClosed
		}
		_, ent, found := sp.findLocked(bi, id.RunID)
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return nil
		}
		isLive = true
		if ent.TierState != TierCold {
			if cur, err := e.extractIdemInfoForEntryLocked(ent, id, hint); err == nil {
				info = cur
			}
			sp.mu.RUnlock()
			return nil
		}
		loc := cold.ColdLoc(ent.ColdLoc)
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

	var keyBuf [8]idemKey
	for {
		lockWalCkpt()
		var lockedStripes lockedIdemStripes
		if rc == nil {
			lockKeys := migrateIdemKeys(info, newLocalKeys, keyBuf[:0])
			lockedStripes = e.idem.lockStripesSorted(lockKeys)
			idem, err = e.migrateIdemLocked(id.RunID, info, newLocalKeys, keys.GlobalKey, nowMS)
			if err != nil {
				lockedStripes.unlock()
				unlockMigrate()
				return err
			}
		}

		metaAux, err := encodeMetaAux(&s.Metadata.Config, metaAuxKeys{
			LocalKeys:       newLocalKeys,
			PrevLocalKeys:   idem.prevLocalKeys,
			GlobalKey:       keys.GlobalKey,
			PrevGlobalKeys:  idem.prevGlobalKeys,
			IdemExpiresAtMS: idem.expiresAtMS,
		})
		if err != nil {
			lockedStripes.unlock()
			unlockMigrate()
			return err
		}

		// Build new off-heap chunks before swapping under the sprig lock so
		// idempotent/failed Migrate leaves existing state untouched and leaks 0 chunks.
		headH, headChunk, err := e.alloc.AllocClassHint(0, hint)
		if err != nil {
			lockedStripes.unlock()
			unlockMigrate()
			return err
		}
		hdr := hotRunHeader{
			Flags:           hdrFlagMigrated | idem.hdrFlags(),
			RunID:           id.RunID,
			FunctionID:      id.FunctionID,
			AppID:           id.Tenant.AppID,
			EnvID:           id.Tenant.EnvID,
			AccountID:       id.Tenant.AccountID,
			FunctionVersion: int64(s.Metadata.Config.FunctionVersion),
			RequestVersion:  int64(s.Metadata.Config.RequestVersion),
			MetadataSize:    int64(s.Metadata.Metrics.MetadataSize),
			EventSize:       uint32(eventSize),
			StateSize:       uint32(stateSize),
			StepCount:       uint32(stepCount),
		}
		if s.Metadata.Config.HasAI {
			hdr.Flags |= hdrFlagHasAI
		}
		if s.Metadata.Config.ForceStepPlan {
			hdr.Flags |= hdrFlagForceStepPlan
		}
		if !s.Metadata.Config.StartedAt.IsZero() {
			hdr.StartedAtMS = s.Metadata.Config.StartedAt.UnixMilli()
			hdr.Flags |= hdrFlagStartedAtSet
		}
		if !s.Metadata.Config.ScheduledAt.IsZero() {
			hdr.ScheduledAtMS = s.Metadata.Config.ScheduledAt.UnixMilli()
			hdr.Flags |= hdrFlagScheduledAtSet
		}

		abortBuild := func(err error) error {
			hdr.encode(headChunk)
			freeRunChunks(e.alloc, headH, hint)
			lockedStripes.unlock()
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
				mh, err := writeBlobChain(e.alloc, metaAux, hint)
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
				eh, err := writeBlobChain(e.alloc, encodedEvents, hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.EventsHandle = eh
			}
		}

		if len(encodedStepInputs) > 0 {
			sih, err := writeBlobChain(e.alloc, encodedStepInputs, hint)
			if err != nil {
				return abortBuild(err)
			}
			hdr.StepInputsHandle = sih
		}

		// Pack steps inline inside HeadChunk when s.Steps and s.Stack are a clean
		// 1:1 unique match fitting within HeadChunk; otherwise store externally to
		// preserve arbitrary mismatched Stack/Steps layouts verbatim.
		canInlineSteps := len(s.Steps) > 0 && len(s.Steps) == len(s.Stack) && len(s.Steps) <= inlineMaxSteps
		if canInlineSteps {
			seen := make(map[string]struct{}, len(s.Stack))
			totalFrames := 0
			avail := len(headChunk) - hdr.inlineStepsEnd()
			for _, sid := range s.Stack {
				raw, ok := s.Steps[sid]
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
			for _, sid := range s.Stack {
				fitted, err := appendInlineStep(headChunk, &hdr, sid, s.Steps[sid])
				if err != nil {
					return abortBuild(err)
				}
				if !fitted {
					return abortBuild(ErrCorruptFrame)
				}
			}
		} else {
			// Preserve exact Stack order while storing all steps in binary framing,
			// setting stepDirEntry.StackIndex to the actual index in s.Stack.
			if len(s.Steps) > 0 {
				dirH, dirCap, _, _, err := prepareStepDirCapacity(e.alloc, &hdr, len(s.Steps), hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.StepDirHandle = dirH
				hdr.StepDirCap = dirCap

				written := make(map[string]struct{}, len(s.Steps))
				for stackIdx, sid := range s.Stack {
					raw, ok := s.Steps[sid]
					if !ok {
						continue
					}
					if _, dup := written[sid]; dup {
						continue
					}
					written[sid] = struct{}{}
					sh, off, fLen, err := appendFramedStep(e.alloc, &hdr, sid, raw, hint)
					if err != nil {
						return abortBuild(err)
					}
					var sFlags uint32
					if maybeInboxPayload(raw) {
						sFlags |= stepDirFlagMaybeInbox
					}
					if _, err := stepDirInsertInto(e.alloc, hdr.StepDirHandle, hdr.StepDirCap, stepDirEntry{
						Hash:       stepIDHash(sid),
						Handle:     sh,
						Offset:     off,
						FrameLen:   fLen,
						StackIndex: uint32(stackIdx),
						Flags:      sFlags,
					}, hint); err != nil {
						return abortBuild(err)
					}
					hdr.StepDirCount++
				}
				// Any step not listed in Stack (deterministic sorted order).
				if len(written) < len(s.Steps) {
					extra := make([]string, 0, len(s.Steps)-len(written))
					for sid := range s.Steps {
						if _, ok := written[sid]; !ok {
							extra = append(extra, sid)
						}
					}
					sort.Strings(extra)
					for _, sid := range extra {
						raw := s.Steps[sid]
						sh, off, fLen, err := appendFramedStep(e.alloc, &hdr, sid, raw, hint)
						if err != nil {
							return abortBuild(err)
						}
						var sFlags uint32
						if maybeInboxPayload(raw) {
							sFlags |= stepDirFlagMaybeInbox
						}
						if _, err := stepDirInsertInto(e.alloc, hdr.StepDirHandle, hdr.StepDirCap, stepDirEntry{
							Hash:       stepIDHash(sid),
							Handle:     sh,
							Offset:     off,
							FrameLen:   fLen,
							StackIndex: math.MaxUint32,
							Flags:      sFlags,
						}, hint); err != nil {
							return abortBuild(err)
						}
						hdr.StepDirCount++
					}
				}
			}
			for _, sid := range s.Stack {
				if err := appendStackID(e.alloc, &hdr, sid, hint); err != nil {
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
				ph, err := writeBlobChain(e.alloc, encodedPending, hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.PendingHandle = ph
				hdr.PendingCount = uint16(pendingCount)
			}
		}

		if len(s.Defers) > 0 {
			keys := make([]string, 0, len(s.Defers))
			for k := range s.Defers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			stored := make([]storedDefer, 0, len(keys))
			var agg uint64
			for _, k := range keys {
				d := s.Defers[k]
				var inH SlabHandle
				if len(d.Input) > 0 {
					var err error
					inH, err = writeBlobChain(e.alloc, d.Input, hint)
					if err != nil {
						for _, prev := range stored {
							freeChunkChain(e.alloc, prev.InputHandle, hint)
						}
						return abortBuild(err)
					}
				}
				agg += uint64(len(d.Input))
				if agg > math.MaxUint32 {
					freeChunkChain(e.alloc, inH, hint)
					for _, prev := range stored {
						freeChunkChain(e.alloc, prev.InputHandle, hint)
					}
					return abortBuild(ErrChunkTooLarge)
				}
				var metaCopy json.RawMessage
				hasMeta := len(d.Meta) > 0
				if hasMeta {
					metaCopy = append([]byte(nil), d.Meta...)
				}
				hashedID := d.HashedID
				if hashedID == "" {
					hashedID = k
				}
				stored = append(stored, storedDefer{
					FnSlug:         d.FnSlug,
					HashedID:       hashedID,
					ScheduleStatus: d.ScheduleStatus,
					InputLen:       uint32(len(d.Input)),
					InputHandle:    inH,
					HasMeta:        hasMeta,
					Meta:           metaCopy,
				})
			}
			encDefers, err := encodeStoredDefers(stored)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.InputHandle, hint)
				}
				return abortBuild(err)
			}
			dh, err := writeBlobChain(e.alloc, encDefers, hint)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.InputHandle, hint)
				}
				return abortBuild(err)
			}
			hdr.DefersHandle = dh
			hdr.DeferCount = uint16(len(stored))
			hdr.DeferAggBytes = uint32(agg)
		}

		if len(s.InboxWaits.Waits) > 0 || len(s.InboxWaits.Closed) > 0 || len(s.InboxWaits.Answered) > 0 {
			ist := newStoredInboxState()
			for _, w := range s.InboxWaits.Waits {
				ist.Waits[w.Inbox] = cloneInboxWait(w)
			}
			for _, inbox := range s.InboxWaits.Closed {
				ist.Closed[inbox] = "1"
			}
			for _, a := range s.InboxWaits.Answered {
				ist.Answered[inboxAnswerKey(a.Inbox, a.WaitID)] = a
			}
			encInbox, err := encodeInboxState(ist)
			if err != nil {
				return abortBuild(err)
			}
			ih, err := writeBlobChain(e.alloc, encInbox, hint)
			if err != nil {
				return abortBuild(err)
			}
			hdr.InboxHandle = ih
		}

		hdr.encode(headChunk)

		sp, bi, ok := e.index.tryLockSprig(id.RunID)
		if !ok {
			return abortBuild(ErrEngineClosed)
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if found && ent.TierState == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			freeRunChunks(e.alloc, headH, hint)
			lockedStripes.unlock()
			unlockWalCkpt()
			e.waitFlushEpoch(epoch)
			continue
		}
		if rc == nil {
			// a concurrent Create, Migrate or Delete changed the run after the
			// peek.  the locked keys then come from old metadata, and a key of
			// the run is left out of its record.
			changed := (found && ent.IsLive()) != isLive
			if !changed && isLive {
				if ent.TierState == TierCold {
					changed = cold.ColdLoc(ent.ColdLoc) != peekedColdLoc
				} else if cur, err := e.extractIdemInfoForEntryLocked(ent, id, hint); err == nil {
					changed = !runIdemInfoKeysEqual(cur, info)
				}
			}
			if changed {
				sp.mu.Unlock()
				freeRunChunks(e.alloc, headH, hint)
				lockedStripes.unlock()
				unlockWalCkpt()
				if err := peekRun(); err != nil {
					unlockMigrate()
					return err
				}
				continue
			}
		}
		if found {
			nextGen := e.nextGenAboveColdTombstones(rc, id.RunID, ent.Generation)

			walLSN = 0
			if e.wal != nil || rc != nil {
				if rc != nil {
					walLSN = rc.lsn
				} else {
					payload, encErr := encodeWALMigrateRun(nowMS, s, metaAux, encodedEvents, encodedStepInputs, idem.hdrFlags(), nextGen)
					if encErr != nil {
						sp.mu.Unlock()
						return abortBuild(encErr)
					}
					walSA, err = e.stageWAL(rc, id.RunID, wal.RecMigrateRun, payload)
					if err != nil {
						sp.mu.Unlock()
						return abortBuild(err)
					}
					walLSN = walSA.LSN()
				}
			} else if rc == nil && e.fenced.Load() {
				sp.mu.Unlock()
				return abortBuild(ErrFenced)
			}

			if ent.IsLive() {
				oldHandle = SlabHandle(ent.HotHandle)
				oldColdLoc = cold.ColdLoc(ent.ColdLoc)
				oldColdGen = sp.syncMeta[slot].coldBlockVer()
				if oldColdGen == 0 {
					oldColdGen = ent.Generation
				}
				if !oldColdLoc.IsZero() && e.cold != nil {
					// the run has no ColdLoc after this.  with the pin, defrag keeps
					// the old cold record until its tombstone is durable, because a
					// crash before the Migrate record is durable rolls the run back.
					e.recordUnpersistedColdDelete(id.RunID, walLSN, oldColdGen)
					inFlightColdDel = true
					e.inFlightColdDeletes.Add(1)
				}
			} else if ent.TierState == TierTombstone {
				sp.unlinkTombstoneLocked(slot)
				sp.liveCount.Store(sp.liveCount.Load() + 1)
			}
			// until this record commits, an older FirstUnflushedLSN stays.  the
			// WAL from it holds committed state that is not in cold, and a
			// truncate of this record needs it.  follower apply replays only
			// committed records.  a restart or a rebuild replays the local WAL,
			// which can hold records above the commit point.
			firstLSN := walLSN
			if prev := sp.syncMeta[slot].FirstUnflushedLSN; prev > 0 && prev < walLSN &&
				(ent.IsLive() || sp.syncMeta[slot].DeleteLSN > e.committedLSN.Load()) &&
				(rc == nil || rc.skipTombFlush && e.commitTrackingEnabled.Load() && walLSN > e.committedLSN.Load()) {
				firstLSN = prev
			}
			ent.HotHandle = uint64(headH)
			ent.ColdLoc = 0
			ent.Generation = nextGen
			oldGen = ent.Generation
			ent.StateSize = hdr.StateSize
			ent.LastTouchSec = nowSec
			ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
			ent.StepCount = satUint16(hdr.StepCount)
			ent.ReqVersion = clampInt16Cache(hdr.RequestVersion)
			ent.TierState = TierHot
			ent.Flags = indexFlagsFromHeader(&hdr)
			ent.DeferCount = satUint8(uint32(hdr.DeferCount))
			ent.PendingCount = satUint8(uint32(hdr.PendingCount))
			ent.StartedAtDelta = startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0)
			sp.syncMeta[slot] = SlotSyncMeta{FirstUnflushedLSN: firstLSN, LastMutLSN: walLSN}
			e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
		} else {
			newSlot, err := sp.allocSlotLocked(nowSec, e.index.tombstoneTTLSec)
			if err != nil {
				sp.mu.Unlock()
				return abortBuild(err)
			}

			nextGen := e.nextGenAboveColdTombstones(rc, id.RunID, 0)

			walLSN = 0
			if e.wal != nil || rc != nil {
				if rc != nil {
					walLSN = rc.lsn
				} else {
					payload, encErr := encodeWALMigrateRun(nowMS, s, metaAux, encodedEvents, encodedStepInputs, idem.hdrFlags(), nextGen)
					if encErr != nil {
						sp.entries[newSlot] = RunIndexEntry{NextSlot: sp.freeHead}
						sp.freeHead = newSlot
						sp.mu.Unlock()
						return abortBuild(encErr)
					}
					walSA, err = e.stageWAL(rc, id.RunID, wal.RecMigrateRun, payload)
					if err != nil {
						sp.entries[newSlot] = RunIndexEntry{NextSlot: sp.freeHead}
						sp.freeHead = newSlot
						sp.mu.Unlock()
						return abortBuild(err)
					}
					walLSN = walSA.LSN()
				}
			} else if rc == nil && e.fenced.Load() {
				sp.entries[newSlot] = RunIndexEntry{NextSlot: sp.freeHead}
				sp.freeHead = newSlot
				sp.mu.Unlock()
				return abortBuild(ErrFenced)
			}

			sp.insertNewLocked(bi, newSlot, RunIndexEntry{
				RunID:          id.RunID,
				HotHandle:      uint64(headH),
				Generation:     nextGen,
				StateSize:      hdr.StateSize,
				LastTouchSec:   nowSec,
				MetadataSize:   clampUint32Cache(hdr.MetadataSize),
				StepCount:      satUint16(hdr.StepCount),
				ReqVersion:     clampInt16Cache(hdr.RequestVersion),
				TierState:      TierHot,
				Flags:          indexFlagsFromHeader(&hdr),
				DeferCount:     satUint8(uint32(hdr.DeferCount)),
				PendingCount:   satUint8(uint32(hdr.PendingCount)),
				StartedAtDelta: startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0),
			})
			if walLSN > 0 {
				sp.syncMeta[newSlot].FirstUnflushedLSN = walLSN
				sp.syncMeta[newSlot].LastMutLSN = walLSN
				e.recordInFlightLSNLocked(rc, sp, newSlot, walLSN)
			}
			sp.liveCount.Store(sp.liveCount.Load() + 1)
		}
		sp.mu.Unlock()
		lockedStripes.unlock()
		break
	}

	unlockWalCkpt()

	// Wait for WAL durability and replication completely off sprig, idem, and checkpoint locks.
	waitErr := e.finishWAL(ctx, rc, walSA)
	if waitErr == nil && rc == nil && walLSN > 0 {
		// the committed Migrate record holds the whole run.  the run's
		// unflushed WAL now starts at this record.
		if sp, bi, ok := e.index.tryLockSprig(id.RunID); ok {
			if slot, ent, found := sp.findLocked(bi, id.RunID); found && ent.IsLive() {
				if sm := &sp.syncMeta[slot]; sm.FirstUnflushedLSN > 0 && sm.FirstUnflushedLSN < walLSN {
					sm.FirstUnflushedLSN = walLSN
				}
			}
			sp.mu.Unlock()
		}
	}

	// Preserve any pre-existing idemStore entry when Migrate overwrites a live
	// run (matching Redis v2_adapter.go & sim.Oracle: Create(r1,"K") ->
	// Migrate(r1,"K2") -> Create(r2,"K") still returns ErrIdentifierExists).
	if oldHandle != InvalidHandle && !hasHook {
		freeRunChunks(e.alloc, oldHandle, hint)
	}
	var (
		coldDelErr error
		waitTombs  bool
	)
	if !oldColdLoc.IsZero() && e.cold != nil {
		ambiguousWaitErr := waitErr != nil && !e.closed.Load() &&
			(errors.Is(waitErr, ErrMutationOutcomeUnknown) ||
				errors.Is(waitErr, context.Canceled) ||
				errors.Is(waitErr, context.DeadlineExceeded))
		localReplay := rc != nil && rc.skipTombFlush
		deferUntilCommit := (waitErr == nil && localReplay && e.commitTrackingEnabled.Load() && walLSN > e.committedLSN.Load()) ||
			(ambiguousWaitErr && (e.fenced.Load() || (e.commitTrackingEnabled.Load() && walLSN > e.committedLSN.Load()) || walLSN > e.shardDurableLSN()))
		switch {
		case deferUntilCommit:
			e.deferColdDeleteUntilCommit(id.RunID, oldColdGen, oldColdLoc, walLSN)
		case waitErr == nil || ambiguousWaitErr:
			// Pass oldColdGen (strictly < new ent.Generation) so the old cold copy is
			// tombstoned and its Jumbo/standard blocks are accounted as dead while any
			// future cold flush of the migrated run strictly dominates oldColdGen.
			_, flushed, cErr := e.cold.DeleteRunWithLSN(id.RunID, oldColdGen, oldColdLoc, walLSN)
			if len(flushed) > 0 {
				if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
					advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
				}
			}
			if cErr != nil {
				// Keep the WAL pin and defer for retry via
				// queueCommittedColdDeletesLocked so the old cold copy is
				// tombstoned once the cold store recovers.
				e.deferColdDeleteUntilCommit(id.RunID, oldColdGen, oldColdLoc, walLSN)
				if waitErr == nil {
					coldDelErr = cErr
				}
			} else {
				e.markQueuedColdDelete(id.RunID, oldColdGen)
				if waitErr == nil {
					waitTombs, coldDelErr = e.queuedColdTombstone(rc)
				}
			}
		default:
			e.clearUnpersistedColdDelete(id.RunID, oldColdGen, walLSN)
		}
	}
	if inFlightColdDel {
		e.inFlightColdDeletes.Add(-1)
		e.notifyColdDeleteDone()
	}
	origAlloc := e.alloc
	unlockMigrate()
	if waitTombs {
		e.waitTombFlushPass()
	}

	if oldHandle != InvalidHandle && hasHook {
		e.invokeReclaimHook(origAlloc, hint, id.RunID, oldGen, walLSN, oldHandle)
	}
	if waitErr != nil {
		return waitErr
	}
	return coldDelErr
}

// --- StateLoader ---

func (e *Engine) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statev2.Metadata{}, ErrEngineClosed
	}
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return statev2.Metadata{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return statev2.Metadata{}, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return statev2.Metadata{}, statestore.ErrNotFound
		}
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			headH, _, err := e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.RUnlock()
				return statev2.Metadata{}, err
			}
			md, err := e.loadMetadataLocked(headH, lopts.OmitStackAndStepMetrics, hint)
			sp.mu.RUnlock()
			return md, err
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			md, err := e.loadColdMetadata(coldLoc, lopts.OmitStackAndStepMetrics)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return md, err
		}
		// TierColdWithHotDelta (or TierFlushing from TierColdWithHotDelta)
		headH, _, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return statev2.Metadata{}, err
		}
		md, err := e.loadMetadataLocked(headH, lopts.OmitStackAndStepMetrics, hint)
		sp.mu.RUnlock()
		if err != nil || lopts.OmitStackAndStepMetrics {
			return md, err
		}
		baseStack, err := e.loadColdBaseStack(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		if err != nil {
			return statev2.Metadata{}, err
		}
		merged := make([]string, 0, len(baseStack)+len(md.Stack))
		merged = append(merged, baseStack...)
		merged = append(merged, md.Stack...)
		md.Stack = merged
		return md, nil
	}
}

func (e *Engine) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return nil, statestore.ErrNotFound
		}
		coldLoc := cold.ColdLoc(ent.ColdLoc)
		if ent.TierState == TierHot || (ent.TierState == TierFlushing && coldLoc.IsZero()) {
			headH, _, err := e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, err
			}
			evts, err := e.loadEventsLocked(headH, hint)
			sp.mu.RUnlock()
			return evts, err
		}
		sp.mu.RUnlock()
		evts, err := e.loadColdEvents(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		return evts, err
	}
}

func (e *Engine) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return map[string]json.RawMessage{}, nil
		}
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			headH, _, err := e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, err
			}
			steps, err := e.loadMergedStepsLocked(headH, hint)
			sp.mu.RUnlock()
			return steps, err
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			steps, err := e.loadColdSteps(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return steps, err
		}
		// TierColdWithHotDelta: snapshot hot delta steps under sprig RLock, then
		// merge over cold base outside sprig lock.
		headH, _, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		deltaSteps, err := e.loadMergedStepsLocked(headH, hint)
		sp.mu.RUnlock()
		if err != nil {
			return nil, err
		}
		baseSteps, err := e.loadColdSteps(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for k, v := range deltaSteps {
			baseSteps[k] = v
		}
		return baseSteps, nil
	}
}

func (e *Engine) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return map[string]json.RawMessage{}, nil
		}
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)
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
			if hdr.StepInputsHandle == InvalidHandle {
				sp.mu.RUnlock()
				return map[string]json.RawMessage{}, nil
			}
			buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
			sp.mu.RUnlock()
			if err != nil {
				return nil, err
			}
			return decodeStepInputs(buf)
		}
		if tier == TierColdWithHotDelta || (tier == TierFlushing && !coldLoc.IsZero()) {
			_, headChunk, err := e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, err
			}
			hdr, err := decodeHotRunHeader(headChunk)
			sp.mu.RUnlock()
			if err != nil {
				return nil, err
			}
			if hdr.Flags&hdrFlagColdHasStepInputs == 0 {
				return map[string]json.RawMessage{}, nil
			}
		} else {
			sp.mu.RUnlock()
		}
		inputs, err := e.loadColdStepInputs(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		return inputs, err
	}
}

func (e *Engine) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	out := make(map[string]json.RawMessage)
	if len(stepIDs) == 0 {
		return out, nil
	}
	for {
		clear(out)
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return out, nil
		}
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)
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
			for _, sid := range stepIDs {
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
			res, err := e.loadColdStepsWithIDs(coldLoc, stepIDs)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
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
		for _, sid := range stepIDs {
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
			continue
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

func (e *Engine) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return []string{}, nil
		}
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)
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
			stack, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
			sp.mu.RUnlock()
			return stack, err
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			stack, err := e.loadColdBaseStack(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return stack, err
		}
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
		deltaStack, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		sp.mu.RUnlock()
		if err != nil {
			return nil, err
		}
		baseStack, err := e.loadColdBaseStack(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(baseStack)+len(deltaStack))
		out = append(out, baseStack...)
		out = append(out, deltaStack...)
		return out, nil
	}
}

func (e *Engine) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return []string{}, nil
		}
		if ent.TierState == TierCold {
			coldLoc := cold.ColdLoc(ent.ColdLoc)
			sp.mu.RUnlock()
			pend, err := e.loadColdPending(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return pend, err
		}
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
		pend, err := e.readPendingLocked(headChunk, &hdr, hint)
		sp.mu.RUnlock()
		return pend, err
	}
}

func (e *Engine) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statev2.State{}, ErrEngineClosed
	}
	return e.loadStateWithCommitWaitUnlocked(ctx, id.RunID, hint, true)
}

func (e *Engine) loadStateUnlocked(runID ulid.ULID, hint uint32) (statev2.State, error) {
	return e.loadStateWithCommitWaitUnlocked(context.Background(), runID, hint, false)
}

func (e *Engine) loadStateWithCommitWaitUnlocked(ctx context.Context, runID ulid.ULID, hint uint32, checkCommit bool) (statev2.State, error) {
	for {
		sp, bi, ok := e.index.tryRLockSprig(runID)
		if !ok {
			return statev2.State{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, runID)
		if checkCommit {
			if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
				return statev2.State{}, err
			} else if waited {
				continue
			}
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return statev2.State{}, statestore.ErrNotFound
		}
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			st, err := e.buildStateForEntryLocked(ent, hint)
			sp.mu.RUnlock()
			return st, err
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			st, err := e.loadColdState(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return st, err
		}
		// TierColdWithHotDelta: snapshot hot metadata + delta stack + delta steps
		// under sprig RLock, then merge with cold base outside sprig lock.
		headH, _, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return statev2.State{}, err
		}
		md, err := e.loadMetadataLocked(headH, false, hint)
		if err != nil {
			sp.mu.RUnlock()
			return statev2.State{}, err
		}
		deltaSteps, err := e.loadMergedStepsLocked(headH, hint)
		sp.mu.RUnlock()
		if err != nil {
			return statev2.State{}, err
		}
		coldRun, err := e.coldReadRun(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		if err != nil {
			return statev2.State{}, err
		}
		evts, err := decodeEvents(coldRun.EventsBytes)
		if err != nil {
			return statev2.State{}, err
		}
		mergedStack := make([]string, 0, len(coldRun.StackIDs)+len(md.Stack))
		mergedStack = append(mergedStack, coldRun.StackIDs...)
		mergedStack = append(mergedStack, md.Stack...)
		md.Stack = mergedStack

		steps := make(map[string]json.RawMessage, len(coldRun.Steps)+len(deltaSteps))
		if err := mergeColdRunStepsInto(coldRun, steps); err != nil {
			return statev2.State{}, err
		}
		for k, v := range deltaSteps {
			steps[k] = v
		}
		return statev2.State{
			Metadata: md,
			Events:   evts,
			Steps:    steps,
		}, nil
	}
}

// --- Defers ---
// SaveDefer, SetDeferStatus, and SaveRejectedDefer intentionally return
// statestore.ErrNotFound on missing/deleted runs rather than materializing
// orphan keys as legacy multi-key Redis does.

func (e *Engine) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer, limits statestore.SubRecordLimits) error {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	var (
		sp        *indexSprig
		slot      uint32
		ent       *RunIndexEntry
		headChunk []byte
		hdr       hotRunHeader
		defers    []storedDefer
	)
	for {
		var (
			foundLive bool
			err       error
		)
		sp, slot, ent, _, headChunk, _, foundLive, err = e.lockForMutation(ctx, rc, id.RunID, hint)
		if err != nil {
			return err
		}
		if !foundLive {
			return statestore.ErrNotFound
		}

		hdr, err = decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return err
		}

		defers = nil
		if hdr.DefersHandle != InvalidHandle {
			buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			defers, err = decodeStoredDefers(buf)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
		}

		// Dup check FIRST (before count or aggregate caps). Wait for any
		// uncommitted mutation on this slot so retries cannot observe or
		// return success for an uncommitted or fenced defer/sentinel.
		dupFound := false
		for i := range defers {
			if defers[i].HashedID == d.HashedID {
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
		if limits.MaxCount > 0 && len(defers) >= limits.MaxCount {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return statestore.ErrLimitExceeded
		}
		break
	}
	var err error

	if len(d.Input) > 0 && limits.MaxAggBytes > 0 && int64(hdr.DeferAggBytes)+int64(len(d.Input)) > limits.MaxAggBytes {
		// Persist a Rejected sentinel consuming 1 count slot, 0 input bytes, nil Meta.
		defers = append(defers, storedDefer{
			FnSlug:         d.FnSlug,
			HashedID:       d.HashedID,
			ScheduleStatus: enums.DeferStatusRejected,
		})
		enc, err := encodeStoredDefers(defers)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		newH, err := writeBlobChain(e.alloc, enc, hint)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		var (
			walLSN uint64
			walSA  stagedWAL
		)
		if e.wal != nil || rc != nil {
			if rc != nil {
				walLSN = rc.lsn
			} else {
				payload, encErr := encodeWALSaveDefer(nowMS, id, d, limits)
				if encErr != nil {
					freeChunkChain(e.alloc, newH, hint)
					sp.mu.Unlock()
					return encErr
				}
				walSA, err = e.stageWAL(rc, id.RunID, wal.RecDeferOp, payload)
				if err != nil {
					freeChunkChain(e.alloc, newH, hint)
					sp.mu.Unlock()
					return err
				}
				walLSN = walSA.LSN()
			}
		} else if rc == nil && e.fenced.Load() {
			freeChunkChain(e.alloc, newH, hint)
			sp.mu.Unlock()
			return ErrFenced
		}
		freeChunkChain(e.alloc, hdr.DefersHandle, hint)
		hdr.DefersHandle = newH
		hdr.DeferCount = uint16(len(defers))
		hdr.encode(headChunk)
		ent.DeferCount = satUint8(uint32(hdr.DeferCount))
		ent.Flags = indexFlagsFromHeader(&hdr)
		bumpGeneration(ent)
		ent.LastTouchSec = nowSec
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
			e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
		}
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA); err != nil {
			return err
		}
		return statestore.ErrAggregateExceeded
	}

	var inH SlabHandle
	if len(d.Input) > 0 {
		inH, err = writeBlobChain(e.alloc, d.Input, hint)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
	}
	var metaCopy json.RawMessage
	hasMeta := len(d.Meta) > 0
	if hasMeta {
		metaCopy = append([]byte(nil), d.Meta...)
	}
	defers = append(defers, storedDefer{
		FnSlug:         d.FnSlug,
		HashedID:       d.HashedID,
		ScheduleStatus: d.ScheduleStatus,
		InputLen:       uint32(len(d.Input)),
		InputHandle:    inH,
		HasMeta:        hasMeta,
		Meta:           metaCopy,
	})
	enc, err := encodeStoredDefers(defers)
	if err != nil {
		freeChunkChain(e.alloc, inH, hint)
		sp.mu.Unlock()
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint)
	if err != nil {
		freeChunkChain(e.alloc, inH, hint)
		sp.mu.Unlock()
		return err
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALSaveDefer(nowMS, id, d, limits)
			if encErr != nil {
				freeChunkChain(e.alloc, newH, hint)
				freeChunkChain(e.alloc, inH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecDeferOp, payload)
			if err != nil {
				freeChunkChain(e.alloc, newH, hint)
				freeChunkChain(e.alloc, inH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		freeChunkChain(e.alloc, newH, hint)
		freeChunkChain(e.alloc, inH, hint)
		sp.mu.Unlock()
		return ErrFenced
	}

	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	hdr.DefersHandle = newH
	hdr.DeferCount = uint16(len(defers))
	if len(d.Input) > 0 {
		hdr.DeferAggBytes += uint32(len(d.Input))
	}
	hdr.encode(headChunk)

	ent.DeferCount = satUint8(uint32(hdr.DeferCount))
	ent.Flags = indexFlagsFromHeader(&hdr)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

func (e *Engine) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
	if err != nil {
		return err
	}
	if !foundLive {
		return statestore.ErrNotFound
	}

	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	var defers []storedDefer
	if hdr.DefersHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		defers, err = decodeStoredDefers(buf)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
	}

	foundIdx := -1
	for i := range defers {
		if defers[i].HashedID == hashedID {
			foundIdx = i
			break
		}
	}
	if foundIdx < 0 {
		sp.mu.Unlock()
		return fmt.Errorf("%w for hashedID %q", statestore.ErrSubRecordNotFound, hashedID)
	}

	d := &defers[foundIdx]
	d.ScheduleStatus = status

	var freedInput SlabHandle
	var freedInputLen uint32
	if status == enums.DeferStatusAborted {
		freedInputLen = d.InputLen
		freedInput = d.InputHandle
		d.InputHandle = InvalidHandle
		d.InputLen = 0
	}

	enc, err := encodeStoredDefers(defers)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALSetDeferStatus(nowMS, id, hashedID, status)
			if encErr != nil {
				freeChunkChain(e.alloc, newH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecDeferOp, payload)
			if err != nil {
				freeChunkChain(e.alloc, newH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		freeChunkChain(e.alloc, newH, hint)
		sp.mu.Unlock()
		return ErrFenced
	}

	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	freeChunkChain(e.alloc, freedInput, hint)
	if freedInputLen > 0 {
		if hdr.DeferAggBytes >= freedInputLen {
			hdr.DeferAggBytes -= freedInputLen
		} else {
			hdr.DeferAggBytes = 0
		}
	}
	hdr.DefersHandle = newH
	hdr.encode(headChunk)

	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

func (e *Engine) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string, limits statestore.SubRecordLimits) error {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	var (
		sp        *indexSprig
		slot      uint32
		ent       *RunIndexEntry
		headChunk []byte
		hdr       hotRunHeader
		defers    []storedDefer
	)
	for {
		var (
			foundLive bool
			err       error
		)
		sp, slot, ent, _, headChunk, _, foundLive, err = e.lockForMutation(ctx, rc, id.RunID, hint)
		if err != nil {
			return err
		}
		if !foundLive {
			return statestore.ErrNotFound
		}

		hdr, err = decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return err
		}

		defers = nil
		if hdr.DefersHandle != InvalidHandle {
			buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			defers, err = decodeStoredDefers(buf)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
		}
		dupFound := false
		for i := range defers {
			if defers[i].HashedID == hashedID {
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
		if limits.MaxCount > 0 && len(defers) >= limits.MaxCount {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return statestore.ErrLimitExceeded
		}
		break
	}
	var err error
	defers = append(defers, storedDefer{
		FnSlug:         fnSlug,
		HashedID:       hashedID,
		ScheduleStatus: enums.DeferStatusRejected,
	})
	enc, err := encodeStoredDefers(defers)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALSaveRejectedDefer(nowMS, id, fnSlug, hashedID, limits)
			if encErr != nil {
				freeChunkChain(e.alloc, newH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecDeferOp, payload)
			if err != nil {
				freeChunkChain(e.alloc, newH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		freeChunkChain(e.alloc, newH, hint)
		sp.mu.Unlock()
		return ErrFenced
	}

	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	hdr.DefersHandle = newH
	hdr.DeferCount = uint16(len(defers))
	hdr.encode(headChunk)

	ent.DeferCount = satUint8(uint32(hdr.DeferCount))
	ent.Flags = indexFlagsFromHeader(&hdr)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

func (e *Engine) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return make(map[string]statev2.Defer), nil
		}
		if ent.TierState == TierCold {
			if ent.DeferCount == 0 {
				sp.mu.RUnlock()
				return make(map[string]statev2.Defer), nil
			}
			coldLoc := cold.ColdLoc(ent.ColdLoc)
			sp.mu.RUnlock()
			res, err := e.loadColdDefers(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return res, err
		}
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
		out := make(map[string]statev2.Defer)
		if hdr.DefersHandle == InvalidHandle {
			sp.mu.RUnlock()
			return out, nil
		}
		buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		defers, err := decodeStoredDefers(buf)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		for _, sd := range defers {
			var input json.RawMessage
			if sd.InputHandle != InvalidHandle {
				inBytes, err := readBlobChain(e.alloc, sd.InputHandle, hint)
				if err != nil {
					sp.mu.RUnlock()
					return nil, err
				}
				if len(inBytes) > 0 {
					input = inBytes
				}
			}
			var meta json.RawMessage
			if sd.HasMeta && len(sd.Meta) > 0 {
				meta = append([]byte(nil), sd.Meta...)
			}
			out[sd.HashedID] = statev2.Defer{
				FnSlug:         sd.FnSlug,
				HashedID:       sd.HashedID,
				ScheduleStatus: sd.ScheduleStatus,
				Input:          input,
				Meta:           meta,
			}
		}
		sp.mu.RUnlock()
		return out, nil
	}
}

func (e *Engine) LoadDefersMeta(ctx context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return make(map[string]statev2.DeferMeta), nil
		}
		if ent.TierState == TierCold {
			if ent.DeferCount == 0 {
				sp.mu.RUnlock()
				return make(map[string]statev2.DeferMeta), nil
			}
			coldLoc := cold.ColdLoc(ent.ColdLoc)
			sp.mu.RUnlock()
			res, err := e.loadColdDefersMeta(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return res, err
		}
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
		out := make(map[string]statev2.DeferMeta)
		if hdr.DefersHandle == InvalidHandle {
			sp.mu.RUnlock()
			return out, nil
		}
		buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		defers, err := decodeStoredDefers(buf)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		for _, sd := range defers {
			var meta json.RawMessage
			if sd.HasMeta && len(sd.Meta) > 0 {
				meta = append([]byte(nil), sd.Meta...)
			}
			out[sd.HashedID] = statev2.DeferMeta{
				FnSlug:         sd.FnSlug,
				HashedID:       sd.HashedID,
				ScheduleStatus: sd.ScheduleStatus,
				Meta:           meta,
			}
		}
		sp.mu.RUnlock()
		return out, nil
	}
}

// --- Inbox ---
// SaveInboxMessage, RecordInboxWait, and CloseInbox intentionally return
// statestore.ErrNotFound on missing/deleted runs rather than materializing
// orphan inbox keys as legacy multi-key Redis does.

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

func (e *Engine) SaveInboxMessage(ctx context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return nil, ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		loadedColdLoc cold.ColdLoc
		coldBase      *cold.ColdRunData
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
		if err != nil {
			return nil, err
		}
		if !foundLive {
			return nil, statestore.ErrNotFound
		}
		if coldLoc.IsZero() {
			coldBase = nil
		} else if coldLoc != loadedColdLoc {
			sp.mu.Unlock()
			cb, rErr := e.coldReadRun(coldLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					continue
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

		ist, err := e.loadInboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if _, isClosed := ist.Closed[msg.Inbox]; isClosed {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return nil, wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return nil, statestore.ErrMailboxClosed
		}

		var (
			stagedMsg *stagedStepAppend
			stagedCut *stagedStepAppend
			addedMsg  bool
			msgLen    uint32
			cutLen    uint32
			addedCut  bool
		)
		existingData, exists, err := e.lookupStepDataLocked(headChunk, &hdr, msg.StepID, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if !exists && coldBase != nil {
			existingData, exists = coldBaseLookupStep(coldBase, msg.StepID)
		}
		if exists {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return nil, wErr
			} else if waited {
				continue
			}
			if !bytes.Equal(existingData, msg.Value) {
				sp.mu.Unlock()
				return nil, statestore.ErrDuplicateItem
			}
			// Idempotent: write nothing, still evaluate wait below.
		} else {
			if msg.MaxSteps > 0 && int(hdr.StepCount) >= msg.MaxSteps {
				sp.mu.Unlock()
				return nil, statestore.ErrLimitExceeded
			}
			if msg.MaxStateSize > 0 && int(hdr.StateSize)+len(msg.Value) > msg.MaxStateSize {
				sp.mu.Unlock()
				return nil, statestore.ErrAggregateExceeded
			}
			if uint64(hdr.StateSize)+uint64(len(msg.Value)) > math.MaxUint32 {
				sp.mu.Unlock()
				return nil, ErrChunkTooLarge
			}
			stagedMsg, err = e.stageStepAndStackLocked(headChunk, &hdr, msg.StepID, msg.Value, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			addedMsg = true
			msgLen = uint32(len(msg.Value))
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
		}
		logInboxWAL := func() (stagedWAL, error) {
			if rc != nil {
				return stagedWAL{sa: wal.StagedAppend{LSN: rc.lsn}}, nil
			}
			if e.wal == nil {
				if e.fenced.Load() {
					return stagedWAL{}, ErrFenced
				}
				return stagedWAL{}, nil
			}
			payload, encErr := encodeWALSaveInboxMessage(nowMS, id, msg)
			if encErr != nil {
				return stagedWAL{}, encErr
			}
			return e.stageWAL(rc, id.RunID, wal.RecInboxOp, payload)
		}

		wait, hasWait := ist.Waits[msg.Inbox]
		if !hasWait {
			var walSA stagedWAL
			if addedMsg {
				var wErr error
				walSA, wErr = logInboxWAL()
				if wErr != nil {
					rollbackAll()
					sp.mu.Unlock()
					return nil, wErr
				}
				commitAll()
				hdr.encode(headChunk)
				e.syncIndexEntry(&hdr, ent, nowSec)
				if walSA.LSN() > 0 {
					e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
					e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
				}
			}
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA); err != nil {
				return nil, err
			}
			return nil, nil
		}

		if wait.Batch != nil {
			cut, err := e.inboxCutWithColdBase(headChunk, &hdr, coldBase, msg.Inbox, wait.Seen, wait.Batch.Max, hint)
			if err != nil {
				rollbackAll()
				sp.mu.Unlock()
				return nil, err
			}
			if cut == "" {
				var walSA stagedWAL
				if addedMsg {
					var wErr error
					walSA, wErr = logInboxWAL()
					if wErr != nil {
						rollbackAll()
						sp.mu.Unlock()
						return nil, wErr
					}
					commitAll()
					hdr.encode(headChunk)
					e.syncIndexEntry(&hdr, ent, nowSec)
					if walSA.LSN() > 0 {
						e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
						e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
					}
				}
				sp.mu.Unlock()
				if err := e.finishWAL(ctx, rc, walSA); err != nil {
					return nil, err
				}
				return nil, nil
			}
			cutExists, err := e.stepExistsLocked(headChunk, &hdr, wait.ID, hint)
			if err != nil {
				rollbackAll()
				sp.mu.Unlock()
				return nil, err
			}
			if !cutExists && coldBase != nil {
				_, cutExists = coldBaseLookupStep(coldBase, wait.ID)
			}
			if !cutExists {
				val := encodeInboxCutValue(cut)
				if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
					rollbackAll()
					sp.mu.Unlock()
					return nil, ErrChunkTooLarge
				}
				stagedCut, err = e.stageStepAndStackLocked(headChunk, &hdr, wait.ID, val, hint)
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
			cut, err := e.inboxCutWithColdBase(headChunk, &hdr, coldBase, msg.Inbox, wait.Seen, &one, hint)
			if err != nil {
				rollbackAll()
				sp.mu.Unlock()
				return nil, err
			}
			if cut == "" {
				var walSA stagedWAL
				if addedMsg {
					var wErr error
					walSA, wErr = logInboxWAL()
					if wErr != nil {
						rollbackAll()
						sp.mu.Unlock()
						return nil, wErr
					}
					commitAll()
					hdr.encode(headChunk)
					e.syncIndexEntry(&hdr, ent, nowSec)
					if walSA.LSN() > 0 {
						e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
						e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
					}
				}
				sp.mu.Unlock()
				if err := e.finishWAL(ctx, rc, walSA); err != nil {
					return nil, err
				}
				return nil, nil
			}
		}

		prepPend, err := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.ID)
		if err != nil {
			rollbackAll()
			sp.mu.Unlock()
			return nil, err
		}
		walSA, wErr := logInboxWAL()
		if wErr != nil {
			rollbackAll()
			sp.mu.Unlock()
			return nil, wErr
		}
		commitAll()
		prepPend.commit(e.alloc, headChunk, &hdr, hint)
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		if walSA.LSN() > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
			e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
		}
		hasPend := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA); err != nil {
			return nil, err
		}
		return &statev2.InboxWake{
			Wait:        cloneInboxWait(wait),
			MessageStep: msg.StepID,
			HasPending:  hasPend,
		}, nil
	}
}

func (e *Engine) RecordInboxWait(ctx context.Context, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return nil, ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		loadedColdLoc cold.ColdLoc
		coldBase      *cold.ColdRunData
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
		if err != nil {
			return nil, err
		}
		if !foundLive {
			return nil, statestore.ErrNotFound
		}
		if coldLoc.IsZero() {
			coldBase = nil
		} else if coldLoc != loadedColdLoc {
			sp.mu.Unlock()
			cb, rErr := e.coldReadRun(coldLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					continue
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

		ist, err := e.loadInboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}

		logWaitWAL := func() (stagedWAL, error) {
			if rc != nil {
				return stagedWAL{sa: wal.StagedAppend{LSN: rc.lsn}}, nil
			}
			if e.wal == nil {
				if e.fenced.Load() {
					return stagedWAL{}, ErrFenced
				}
				return stagedWAL{}, nil
			}
			payload, encErr := encodeWALRecordInboxWait(nowMS, id, wait)
			if encErr != nil {
				return stagedWAL{}, encErr
			}
			return e.stageWAL(rc, id.RunID, wal.RecInboxOp, payload)
		}

		if _, isClosed := ist.Closed[wait.Inbox]; isClosed {
			prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.ID)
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
			e.syncIndexEntry(&hdr, ent, nowSec)
			if walSA.LSN() > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
				e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
			}
			hasPend := hdr.PendingCount > 0
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA); err != nil {
				return nil, err
			}
			return &statev2.InboxWake{
				Wait:       cloneInboxWait(wait),
				Closed:     true,
				HasPending: hasPend,
			}, nil
		}

		if wait.ParallelCoalesceKey != "" {
			inPend, err := e.isPendingLocked(headChunk, &hdr, wait.ID, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			if !inPend {
				if wait.Batch != nil {
					saved, err := e.stepExistsLocked(headChunk, &hdr, wait.ID, hint)
					if err != nil {
						sp.mu.Unlock()
						return nil, err
					}
					if !saved && coldBase != nil {
						_, saved = coldBaseLookupStep(coldBase, wait.ID)
					}
					if saved {
						hasPend := hdr.PendingCount > 0
						sp.mu.Unlock()
						return &statev2.InboxWake{
							Wait:       cloneInboxWait(wait),
							HasPending: hasPend,
						}, nil
					}
				} else if ans, ok := ist.Answered[inboxAnswerKey(wait.Inbox, wait.ID)]; ok {
					hasPend := hdr.PendingCount > 0
					sp.mu.Unlock()
					return &statev2.InboxWake{
						Wait:        cloneInboxWait(wait),
						MessageStep: ans.MessageStep,
						HasPending:  hasPend,
					}, nil
				}
				sp.mu.Unlock()
				return &statev2.InboxWake{
					Wait:  cloneInboxWait(wait),
					Ended: true,
				}, nil
			}
		}

		ist.Waits[wait.Inbox] = cloneInboxWait(wait)
		if wait.Batch != nil {
			cut, err := e.inboxCutWithColdBase(headChunk, &hdr, coldBase, wait.Inbox, wait.Seen, wait.Batch.Max, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			if cut == "" && wait.Batch.Unread {
				cut, err = e.inboxCutWithColdBase(headChunk, &hdr, coldBase, wait.Inbox, "", nil, hint)
				if err != nil {
					sp.mu.Unlock()
					return nil, err
				}
			}
			// Stage updated inbox blob BEFORE appending the batch cut step so OOM on
			// either allocation leaves hdr, headChunk, and existing slabs untouched.
			newInboxH, err := e.stageInboxLocked(ist, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			if wait.Batch.Drain || wait.Batch.Unread || cut != "" {
				var stagedCut *stagedStepAppend
				var cutLen uint32
				cutExists, err := e.stepExistsLocked(headChunk, &hdr, wait.ID, hint)
				if err != nil {
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, err
				}
				if !cutExists && coldBase != nil {
					_, cutExists = coldBaseLookupStep(coldBase, wait.ID)
				}
				if !cutExists {
					val := encodeInboxCutValue(cut)
					if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
						freeChunkChain(e.alloc, newInboxH, hint)
						sp.mu.Unlock()
						return nil, ErrChunkTooLarge
					}
					stagedCut, err = e.stageStepAndStackLocked(headChunk, &hdr, wait.ID, val, hint)
					if err != nil {
						freeChunkChain(e.alloc, newInboxH, hint)
						sp.mu.Unlock()
						return nil, err
					}
					cutLen = uint32(len(val))
				}
				prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.ID)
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
				e.syncIndexEntry(&hdr, ent, nowSec)
				if walSA.LSN() > 0 {
					e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
					e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
				}
				hasPend := hdr.PendingCount > 0
				sp.mu.Unlock()
				if err := e.finishWAL(ctx, rc, walSA); err != nil {
					return nil, err
				}
				return &statev2.InboxWake{
					Wait:       cloneInboxWait(wait),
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
			e.syncIndexEntry(&hdr, ent, nowSec)
			if walSA.LSN() > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
				e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
			}
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA); err != nil {
				return nil, err
			}
			return nil, nil
		}

		one := 1
		first, err := e.inboxCutWithColdBase(headChunk, &hdr, coldBase, wait.Inbox, wait.Seen, &one, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if first != "" {
			ist.Answered[inboxAnswerKey(wait.Inbox, wait.ID)] = statev2.InboxAnswer{
				Inbox:       wait.Inbox,
				WaitID:      wait.ID,
				MessageStep: first,
			}
			newInboxH, err := e.stageInboxLocked(ist, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.ID)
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
			e.syncIndexEntry(&hdr, ent, nowSec)
			if walSA.LSN() > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
				e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
			}
			hasPend := hdr.PendingCount > 0
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA); err != nil {
				return nil, err
			}
			return &statev2.InboxWake{
				Wait:        cloneInboxWait(wait),
				MessageStep: first,
				HasPending:  hasPend,
			}, nil
		}

		newInboxH, err := e.stageInboxLocked(ist, hint)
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
		e.syncIndexEntry(&hdr, ent, nowSec)
		if walSA.LSN() > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, walSA.LSN())
			e.recordInFlightLSNLocked(rc, sp, slot, walSA.LSN())
		}
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func (e *Engine) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return nil, ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		checkedColdLoc cold.ColdLoc
		coldStepSaved  bool
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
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
		ist, err := e.loadInboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		wait, exists := ist.Waits[inbox]
		if !exists || wait.ID != waitID {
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
					continue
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
				sp.mu.Unlock()
				return nil, ErrChunkTooLarge
			}
			staged, err = e.stageStepAndStackLocked(headChunk, &hdr, waitID, data, hint)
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
		if e.wal != nil || rc != nil {
			if rc != nil {
				walLSN = rc.lsn
			} else {
				payload, encErr := encodeWALTimeoutInboxWait(nowMS, id, inbox, waitID, data)
				if encErr != nil {
					if staged != nil {
						staged.rollback(e.alloc, &hdr, hint)
					}
					sp.mu.Unlock()
					return nil, encErr
				}
				walSA, err = e.stageWAL(rc, id.RunID, wal.RecInboxOp, payload)
				if err != nil {
					if staged != nil {
						staged.rollback(e.alloc, &hdr, hint)
					}
					sp.mu.Unlock()
					return nil, err
				}
				walLSN = walSA.LSN()
			}
		} else if rc == nil && e.fenced.Load() {
			if staged != nil {
				staged.rollback(e.alloc, &hdr, hint)
			}
			sp.mu.Unlock()
			return nil, ErrFenced
		}

		if staged != nil {
			staged.commit(e.alloc, hint)
			hdr.StepCount++
			hdr.StateSize += uint32(len(data))
		}
		prepPend.commit(e.alloc, headChunk, &hdr, hint)
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
			e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
		}
		hasPend := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA); err != nil {
			return nil, err
		}
		return &statev2.InboxWake{
			Wait:       cloneInboxWait(wait),
			TimedOut:   true,
			HasPending: hasPend,
		}, nil
	}
}

func (e *Engine) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, false, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return nil, false, ErrFenced
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		loadedColdLoc cold.ColdLoc
		coldBase      *cold.ColdRunData
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
		if err != nil {
			return nil, false, err
		}
		if !foundLive {
			return nil, false, statestore.ErrNotFound
		}
		if coldLoc.IsZero() {
			coldBase = nil
		} else if coldLoc != loadedColdLoc {
			sp.mu.Unlock()
			cb, rErr := e.coldReadRun(coldLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					continue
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
		ist, err := e.loadInboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}

		saved, err := e.stepExistsLocked(headChunk, &hdr, closing.StepID, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}
		if !saved && coldBase != nil {
			_, saved = coldBaseLookupStep(coldBase, closing.StepID)
		}
		var cut string
		if !saved {
			cut, err = e.inboxCutWithColdBase(headChunk, &hdr, coldBase, closing.Inbox, "", nil, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, false, err
			}
		}

		// Stage updated inbox blob BEFORE appending the close step so OOM on either
		// allocation leaves hdr, headChunk, and RunIndexEntry untouched.
		ist.Closed[closing.Inbox] = closing.StepID
		newInboxH, err := e.stageInboxLocked(ist, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}
		var stagedCut *stagedStepAppend
		var cutLen uint32
		if !saved {
			val := encodeInboxCutValue(cut)
			if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return nil, false, ErrChunkTooLarge
			}
			stagedCut, err = e.stageStepAndStackLocked(headChunk, &hdr, closing.StepID, val, hint)
			if err != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return nil, false, err
			}
			cutLen = uint32(len(val))
		}

		wait, hasWait := ist.Waits[closing.Inbox]
		var prepPend preparedPendingRemoval
		if hasWait {
			prepPend, err = e.preparePendingRemovalLocked(headChunk, &hdr, hint, closing.StepID, wait.ID)
		} else {
			prepPend, err = e.preparePendingRemovalLocked(headChunk, &hdr, hint, closing.StepID)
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
		if e.wal != nil || rc != nil {
			if rc != nil {
				walLSN = rc.lsn
			} else {
				payload, encErr := encodeWALCloseInbox(nowMS, id, closing)
				if encErr != nil {
					if stagedCut != nil {
						stagedCut.rollback(e.alloc, &hdr, hint)
					}
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, false, encErr
				}
				walSA, err = e.stageWAL(rc, id.RunID, wal.RecInboxOp, payload)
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
		} else if rc == nil && e.fenced.Load() {
			if stagedCut != nil {
				stagedCut.rollback(e.alloc, &hdr, hint)
			}
			freeChunkChain(e.alloc, newInboxH, hint)
			sp.mu.Unlock()
			return nil, false, ErrFenced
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
			e.syncIndexEntry(&hdr, ent, nowSec)
			if walLSN > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
				e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
			}
			hp := hdr.PendingCount > 0
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA); err != nil {
				return nil, false, err
			}
			return &statev2.InboxWake{
				Wait:       cloneInboxWait(wait),
				Closed:     true,
				HasPending: hp,
			}, hp, nil
		}

		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
			e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
		}
		hp := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA); err != nil {
			return nil, false, err
		}
		return nil, hp, nil
	}
}

func (e *Engine) DeleteInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string) error {
	rc := e.getReplayCtx(ctx)
	hint := uint32(e.index.SprigFor(id.RunID))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return ErrFenced
	}
	// Fast-path under RLock so no-op DeleteInboxWait on a missing run or a
	// TierCold run with no inbox never wakes the run into DRAM delta chunks.
	spCheck, biCheck, okCheck := e.index.tryRLockSprig(id.RunID)
	if !okCheck {
		return ErrEngineClosed
	}
	_, entCheck, foundCheck := spCheck.findLocked(biCheck, id.RunID)
	noOp := !foundCheck || !entCheck.IsLive() || (entCheck.TierState != TierFlushing && entCheck.Flags&FlagHasInbox == 0)
	spCheck.mu.RUnlock()
	if noOp {
		return nil
	}

	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id.RunID, hint)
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
	if hdr.InboxHandle == InvalidHandle {
		sp.mu.Unlock()
		return nil
	}
	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	delete(ist.Answered, inboxAnswerKey(inbox, waitID))
	if wait, exists := ist.Waits[inbox]; exists && wait.ID == waitID {
		delete(ist.Waits, inbox)
	}
	newInboxH, err := e.stageInboxLocked(ist, hint)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.wal != nil || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALDeleteInboxWait(nowMS, id, inbox, waitID)
			if encErr != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id.RunID, wal.RecInboxOp, payload)
			if err != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if rc == nil && e.fenced.Load() {
		freeChunkChain(e.alloc, newInboxH, hint)
		sp.mu.Unlock()
		return ErrFenced
	}
	freeChunkChain(e.alloc, hdr.InboxHandle, hint)
	hdr.InboxHandle = newInboxH
	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, nowSec)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, walLSN)
		e.recordInFlightLSNLocked(rc, sp, slot, walLSN)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA)
}

func (e *Engine) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statev2.InboxWaitSet{}, ErrEngineClosed
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			return statev2.InboxWaitSet{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return statev2.InboxWaitSet{}, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return statev2.InboxWaitSet{}, nil
		}
		if ent.TierState == TierCold {
			if ent.Flags&FlagHasInbox == 0 {
				sp.mu.RUnlock()
				return statev2.InboxWaitSet{}, nil
			}
			coldLoc := cold.ColdLoc(ent.ColdLoc)
			sp.mu.RUnlock()
			ws, err := e.loadColdInboxWaits(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return ws, err
		}
		_, headChunk, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return statev2.InboxWaitSet{}, err
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.RUnlock()
			return statev2.InboxWaitSet{}, err
		}
		if hdr.InboxHandle == InvalidHandle {
			sp.mu.RUnlock()
			return statev2.InboxWaitSet{}, nil
		}
		ist, err := e.loadInboxLocked(&hdr, hint)
		sp.mu.RUnlock()
		if err != nil {
			return statev2.InboxWaitSet{}, err
		}
		return storedInboxToWaitSet(ist), nil
	}
}

// --- Fencing Leases ---

// AcquireLease acquires a token-fenced lease for key with the engine's
// configured LeaseTTL. Fail-closed: returns ErrClaimFull rather than evicting
// live unexpired leases (spilling oldest 50% of the target stripe to NVMe
// auxSpillStore on-demand when auxSpill is configured).
func (e *Engine) AcquireLease(ctx context.Context, key statestore.Key128) (statestore.Lease, error) {
	rc := e.getReplayCtx(ctx)
	if rc == nil {
		// a replayed release that committed frees its claim here, so the claim
		// is free before the next WAL reclaim or snapshot applies the release.
		if err := e.applyCommittedClaimReleases(); err != nil {
			return statestore.Lease{}, err
		}
	}
	ck := claimKey(key)
	routeID := ulid.ULID(key)
	stripe := uint32(auxStripeIndex(key))
	if rc == nil || !rc.holdLifecycle {
		e.lifecycleMu.RLock(stripe)
		defer e.lifecycleMu.RUnlock(stripe)
	}
	if e.closed.Load() {
		return statestore.Lease{}, ErrEngineClosed
	}
	if rc == nil && e.fenced.Load() {
		return statestore.Lease{}, ErrFenced
	}

	st := e.claims.stripeFor(ck)
	useWAL := e.wal != nil && rc == nil

	var (
		checkedSpillGen uint64
		token           uint64
		expiresAtMS     int64
		claimSA         stagedWAL
	)

	for {
		nowMS := e.nowMSFor(rc)
		if useWAL {
			e.walCkptMu.RLock()
		}
		st.mu.Lock()
		if e.claims.closed.Load() || len(st.slots) == 0 {
			st.mu.Unlock()
			if useWAL {
				e.walCkptMu.RUnlock()
			}
			return statestore.Lease{}, ErrEngineClosed
		}
		st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
		existingSlot := st.findSlotLocked(ck)
		if existingSlot != NilSlot && !st.slots[existingSlot].released && nowMS < st.slots[existingSlot].expiresAtMS {
			st.mu.Unlock()
			if useWAL {
				e.walCkptMu.RUnlock()
			}
			return statestore.Lease{Acquired: false}, nil
		}

		// Pure-RAM Bloom pre-check (~5 ns, 0 disk I/O) under st.mu; drop locks
		// ONLY on the ~0.8% FPR or true old-claim hit.
		if existingSlot == NilSlot && e.auxSpill != nil {
			spillGen := e.auxSpill.ClaimGen()
			if spillGen != checkedSpillGen && e.auxSpill.MayContainClaim(ck, nowMS) {
				st.mu.Unlock()
				if useWAL {
					e.walCkptMu.RUnlock()
				}
				_, foundSpill, lErr := e.auxSpill.LookupClaim(ck, nowMS)
				if lErr != nil {
					return statestore.Lease{}, lErr
				}
				if foundSpill {
					return statestore.Lease{Acquired: false}, nil
				}
				checkedSpillGen = spillGen
				continue
			}
		}

		// Ensure slot availability BEFORE staging WAL; spill on-demand if full.
		if existingSlot == NilSlot && !st.hasFreeSlotLocked(1, nowMS) {
			st.mu.Unlock()
			if useWAL {
				e.walCkptMu.RUnlock()
			}
			if e.auxSpill != nil {
				spilledN, spillErr := e.spillClaimStripeIfConfigured(auxStripeIndex(ck))
				if spillErr != nil {
					return statestore.Lease{}, spillErr
				}
				if spilledN > 0 {
					continue
				}
			}
			e.claims.rejectedFull.Add(1)
			return statestore.Lease{}, ErrClaimFull
		}

		expiresAtMS = nowMS + e.claimTTL.Milliseconds()
		token = e.claims.nextToken.Add(1)
		var walLSN uint64
		if useWAL {
			sa, sErr := e.stageWAL(rc, routeID, wal.RecClaimFinalization, encodeWALClaimFinalization(ck, token, expiresAtMS))
			if sErr != nil {
				st.mu.Unlock()
				e.walCkptMu.RUnlock()
				return statestore.Lease{}, sErr
			}
			claimSA = sa
			walLSN = sa.LSN()
		}
		if existingSlot != NilSlot {
			st.fifoUnlinkLocked(existingSlot)
			ent := &st.slots[existingSlot]
			if ent.spilling {
				ent.overridePending++
				ent.spilling = false
			}
			ent.token = token
			ent.expiresAtMS = expiresAtMS
			ent.walLSN = walLSN
			ent.released = false
			ent.releasePending = false
			ent.everSpilled = false
			st.fifoLinkTailLocked(existingSlot)
		} else {
			ent, pErr := st.tryPutLocked(ck, token, expiresAtMS, nowMS)
			if pErr != nil {
				st.mu.Unlock()
				if useWAL {
					e.walCkptMu.RUnlock()
				}
				return statestore.Lease{}, pErr
			}
			ent.walLSN = walLSN
		}
		st.mu.Unlock()
		if useWAL {
			e.walCkptMu.RUnlock()
		}
		break
	}

	if err := e.finishWAL(ctx, rc, claimSA); err != nil {
		return statestore.Lease{}, err
	}

	return statestore.Lease{
		Token:       token,
		Acquired:    true,
		ExpiresAtMS: expiresAtMS,
	}, nil
}

// ReleaseLease durably releases the fencing lease identified by key if its
// active fencing token matches token (checking both hot claimStore and spilled
// NVMe auxSpillStore, and writing RecReleaseFinalization to the WAL for
// replication). Safe to call on a newly promoted primary after failover.
func (e *Engine) ReleaseLease(ctx context.Context, key statestore.Key128, token uint64) error {
	if token == 0 {
		return nil
	}
	return e.releaseFinalizationByKey(ctx, ulid.ULID(key), claimKey(key), token)
}

func (e *Engine) releaseFinalizationByKey(relCtx context.Context, runID ulid.ULID, ck claimKey, claimToken uint64) error {
	if !e.fenced.Load() {
		if err := e.applyCommittedClaimReleases(); err != nil {
			return err
		}
	}
	var staged stagedWAL
	err := e.releaseFinalizationOnce(relCtx, runID, ck, claimToken, &staged)
	if staged.LSN() == 0 {
		if err == nil && !e.fenced.Load() && e.hasCommittedClaimReleases() {
			return e.applyCommittedClaimReleases()
		}
		return err
	}
	defer e.removePendingClaimRelease(staged.LSN())
	// the release record committed.  the second call applies the record to the
	// claim table and the aux spill store and writes no record.
	applyErr := e.releaseFinalizationOnce(relCtx, runID, ck, claimToken, &staged)
	if applyErr != nil {
		// the parked release keeps the record pinned until a later call writes
		// it to the claim table and the aux spill store.
		e.awaitClaimReleaseCommit(ck, claimToken, staged.LSN())
	}
	if err == nil {
		err = applyErr
	}
	return err
}

// releaseFinalizationOnce releases the claim.  when *staged is zero it writes
// the release record, and with commit tracking it then keeps a hot claim in the
// claim table, sets *staged and returns after the wait for the record.  when
// *staged is set it only applies that record.
func (e *Engine) releaseFinalizationOnce(relCtx context.Context, runID ulid.ULID, ck claimKey, claimToken uint64, staged *stagedWAL) error {
	stripe := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return nil
	}
	applyStaged := staged.LSN() > 0
	if e.fenced.Load() && !applyStaged {
		return ErrFenced
	}
	finish := func(sw stagedWAL) error {
		if applyStaged {
			return nil
		}
		return e.finishWAL(relCtx, nil, sw)
	}

	useWAL := e.wal != nil
	curSt := e.claims.stripeFor(ck)
	relSA := *staged
	if useWAL {
		e.walCkptMu.RLock()
	}
	curSt.mu.Lock()
	if e.claims.closed.Load() || len(curSt.slots) == 0 {
		curSt.mu.Unlock()
		if useWAL {
			e.walCkptMu.RUnlock()
		}
		return nil
	}
	if slot := curSt.findSlotLocked(ck); slot != NilSlot && curSt.slots[slot].token == claimToken {
		var (
			needSpillOverride    bool
			pinOverrideForFinish bool
			prevReleasePending   bool
			releaseLSN           uint64
			waitThenFree         bool
		)
		if curSt.slots[slot].released {
			curSt.mu.Unlock()
			if useWAL {
				e.walCkptMu.RUnlock()
			}
			return nil
		}
		if useWAL && !applyStaged {
			sa, sErr := e.stageWAL(nil, runID, wal.RecReleaseFinalization, encodeWALReleaseFinalization(ck, claimToken))
			if sErr != nil {
				curSt.mu.Unlock()
				e.walCkptMu.RUnlock()
				return sErr
			}
			relSA = sa
		}
		ent := &curSt.slots[slot]
		waitForCommit := relSA.LSN() > 0 && !applyStaged && e.commitTrackingEnabled.Load()
		switch {
		case applyStaged && !ent.releasePending:
			// a rebuild during the wait replaced the claim table, and the WAL
			// it replayed has no release record for this claim.  without this
			// check, the release frees a claim that a truncate gave back.
		case waitForCommit:
			// until the wait for the release record ends, a snapshot, a spill
			// and a WAL reclaim read the claim as active.  without this, a
			// reclaim can remove the claim record from the WAL while a
			// truncate can still remove the release record.  the pin keeps
			// the release record until the second call applies it.
			ent.releasePending = true
			waitThenFree = true
			e.addPendingClaimRelease(relSA.LSN())
		case ent.spilling:
			// Spill is in flight for this exact token: keep slot pinned
			// with released=true so concurrent ClaimFinalization
			// immediately re-acquires in RAM while the in-flight spiller
			// emits the IsReleased:true override before freeing the slot.
			ent.released = true
			if useWAL && relSA.LSN() > 0 {
				e.recordSpillingClaimRelease(ck, claimToken, relSA.LSN())
			}
		case ent.everSpilled && e.auxSpill != nil:
			// This claim was mirrored to auxSpill while remaining hot
			// (e.g. during FlushDirtyForSnapshot). Pin the hot slot with
			// released=true and overridePending++ until we emit an
			// IsReleased:true override to auxSpill after finishWAL so
			// subsequent ClaimFinalization never hits the stale spilled copy.
			ent.released = true
			ent.overridePending++
			needSpillOverride = true
			if useWAL {
				releaseLSN = relSA.LSN()
				e.addPendingClaimRelease(releaseLSN)
			}
		case ent.overridePending > 0:
			// An older token's IsReleased override is still in flight; keep
			// the slot pinned until that override completes and frees it.
			// When finishWAL can fail, defer setting ent.released until finish
			// succeeds and pin overridePending+releasePending across the wait
			// so neither the older override nor a spill can evict the slot
			// prematurely and a finish error leaves the claim active.
			if !applyStaged && useWAL {
				prevReleasePending = ent.releasePending
				ent.releasePending = true
				ent.overridePending++
				pinOverrideForFinish = true
				releaseLSN = relSA.LSN()
				e.addPendingClaimRelease(releaseLSN)
			} else {
				ent.released = true
			}
		default:
			curSt.freeSlotLocked(slot)
		}
		curSt.mu.Unlock()
		if useWAL {
			e.walCkptMu.RUnlock()
		}
		if waitThenFree {
			err := e.finishWAL(relCtx, nil, relSA)
			if relSA.LSN() > e.committedLSN.Load() {
				// the record did not commit, so nothing outside the WAL can
				// show the release.  the claim keeps releasePending, and the
				// parked entry takes over the pin until the record commits or a
				// truncate and rebuild remove it.
				e.awaitClaimReleaseCommit(ck, claimToken, relSA.LSN())
				e.removePendingClaimRelease(relSA.LSN())
				return err
			}
			*staged = relSA
			return err
		}
		if releaseLSN > 0 {
			defer e.removePendingClaimRelease(releaseLSN)
		}
		finishDone := false
		if pinOverrideForFinish {
			wErr := finish(relSA)
			finishDone = true
			curSt.mu.Lock()
			if !e.claims.closed.Load() && len(curSt.slots) > 0 {
				if s := curSt.findSlotLocked(ck); s != NilSlot {
					ent := &curSt.slots[s]
					if ent.overridePending > 0 {
						ent.overridePending--
					}
					if wErr != nil {
						if ent.token == claimToken {
							ent.releasePending = prevReleasePending
						} else if ent.released && !ent.spilling && ent.overridePending == 0 && !ent.everSpilled {
							curSt.freeSlotLocked(s)
						}
					} else if ent.token != claimToken {
						if ent.released && !ent.spilling && ent.overridePending == 0 && !ent.everSpilled {
							curSt.freeSlotLocked(s)
						}
					} else {
						ent.releasePending = false
						switch {
						case ent.released:
							if !ent.spilling && ent.overridePending == 0 && !ent.everSpilled {
								curSt.freeSlotLocked(s)
							}
						case ent.spilling:
							ent.released = true
							if releaseLSN > 0 {
								e.recordSpillingClaimRelease(ck, claimToken, releaseLSN)
							}
						case ent.everSpilled && e.auxSpill != nil:
							ent.released = true
							ent.overridePending++
							needSpillOverride = true
						case ent.overridePending > 0:
							ent.released = true
						default:
							curSt.freeSlotLocked(s)
						}
					}
				}
			}
			curSt.mu.Unlock()
			if wErr != nil || !needSpillOverride {
				return wErr
			}
		}
		if !needSpillOverride {
			return finish(relSA)
		}
		if !finishDone {
			if wErr := finish(relSA); wErr != nil {
				parkRelease := e.commitTrackingEnabled.Load() && releaseLSN > 0
				curSt.mu.Lock()
				if !e.claims.closed.Load() && len(curSt.slots) > 0 {
					if s := curSt.findSlotLocked(ck); s != NilSlot {
						ent := &curSt.slots[s]
						if ent.overridePending > 0 {
							ent.overridePending--
						}
						if ent.token == claimToken {
							if ent.released {
								ent.released = false
								if parkRelease {
									ent.releasePending = true
								}
							}
						} else if ent.released && !ent.spilling && ent.overridePending == 0 && !ent.everSpilled {
							curSt.freeSlotLocked(s)
						}
					}
				}
				curSt.mu.Unlock()
				if parkRelease {
					// the aux spill store gets IsReleased only after the record
					// commits, when applyCommittedClaimReleases applies it.
					e.awaitClaimReleaseCommit(ck, claimToken, releaseLSN)
				}
				return wErr
			}
		}
		var failedSpilledOv *spilledClaimEntry
		e.auxSpillMu.Lock()
		var sErr error
		commitTracking := e.commitTrackingEnabled.Load()
		committedLSN := e.committedLSN.Load()
		if (!commitTracking || releaseLSN <= committedLSN) && e.auxSpill.MayContainClaim(ck, 0) {
			curSpilled, curFound, rErr := e.auxSpill.LookupClaim(ck, 0)
			if rErr != nil {
				sErr = rErr
			} else if curFound && curSpilled.Token == claimToken {
				if commitTracking {
					sErr = e.persistCommittedBeforeAuxWrite(releaseLSN, committedLSN)
				}
				if sErr == nil {
					ov := spilledClaimEntry{
						Key:         ck,
						Token:       claimToken,
						ExpiresAtMS: curSpilled.ExpiresAtMS,
						IsReleased:  true,
					}
					sErr = e.auxSpill.SpillClaims([]spilledClaimEntry{ov})
					if sErr != nil {
						failedSpilledOv = &ov
					}
				}
				if sErr == nil && releaseLSN > 0 {
					advanceAtomicMax(&e.auxSpillMaxLSN, releaseLSN)
				}
			}
		}
		e.auxSpillMu.Unlock()

		var replacedByNewer bool
		curSt.mu.Lock()
		if !e.claims.closed.Load() && len(curSt.slots) > 0 {
			if s := curSt.findSlotLocked(ck); s != NilSlot {
				ent := &curSt.slots[s]
				if ent.overridePending > 0 {
					ent.overridePending--
				}
				if sErr == nil {
					if ent.released && !ent.spilling && ent.overridePending == 0 && (ent.token == claimToken || !ent.everSpilled) {
						curSt.freeSlotLocked(s)
					}
				} else if ent.token == claimToken {
					if ent.released {
						ent.released = false
						ent.releasePending = true
					}
				} else {
					replacedByNewer = true
					if ent.released && !ent.spilling && ent.overridePending == 0 && !ent.everSpilled {
						curSt.freeSlotLocked(s)
					}
				}
			}
		}
		curSt.mu.Unlock()
		if sErr != nil {
			if !applyStaged && releaseLSN > 0 {
				e.awaitClaimReleaseCommit(ck, claimToken, releaseLSN)
			} else if replacedByNewer && releaseLSN == 0 && failedSpilledOv != nil {
				e.retainFailedClaimReleaseOverrides([]spilledClaimEntry{*failedSpilledOv})
			}
		}
		return sErr
	}
	curSt.mu.Unlock()
	if useWAL {
		e.walCkptMu.RUnlock()
	}

	// Not in hot claimStore: if this claim was spilled to NVMe auxSpillStore,
	// persist an IsReleased marker segment so spilled claims release cleanly
	// without racing against concurrent SpillAux / ReclaimWAL writes.
	if e.auxSpill != nil {
		e.auxSpillMu.Lock()
		var (
			spilled    spilledClaimEntry
			foundSpill bool
			lErr       error
		)
		if e.auxSpill.MayContainClaim(ck, 0) {
			spilled, foundSpill, lErr = e.auxSpill.LookupClaim(ck, 0)
		}
		e.auxSpillMu.Unlock()
		if lErr != nil {
			return lErr
		}
		if foundSpill && spilled.Token == claimToken {
			var releaseLSN uint64
			if useWAL && applyStaged {
				releaseLSN = relSA.LSN()
				e.addPendingClaimRelease(releaseLSN)
				defer e.removePendingClaimRelease(releaseLSN)
			} else if useWAL {
				e.walCkptMu.RLock()
				sa, sErr := e.stageWAL(nil, runID, wal.RecReleaseFinalization, encodeWALReleaseFinalization(ck, claimToken))
				if sErr == nil {
					releaseLSN = sa.LSN()
					e.addPendingClaimRelease(releaseLSN)
				}
				e.walCkptMu.RUnlock()
				if sErr != nil {
					return sErr
				}
				defer e.removePendingClaimRelease(releaseLSN)
				wErr := e.finishWAL(relCtx, nil, sa)
				if e.commitTrackingEnabled.Load() && (wErr != nil || releaseLSN > e.committedLSN.Load()) {
					// the aux spill store gets the release only after the record
					// commits.  the parked entry keeps its own pin until then.
					e.awaitClaimReleaseCommit(ck, claimToken, releaseLSN)
					return wErr
				}
				if wErr != nil {
					return wErr
				}
			}
			e.auxSpillMu.Lock()
			var sErr error
			commitTracking := e.commitTrackingEnabled.Load()
			committedLSN := e.committedLSN.Load()
			if !commitTracking || releaseLSN <= committedLSN {
				curSpilled, curFound, rErr := e.auxSpill.LookupClaim(ck, 0)
				if rErr != nil {
					sErr = rErr
				} else if curFound && curSpilled.Token == claimToken {
					if commitTracking {
						sErr = e.persistCommittedBeforeAuxWrite(releaseLSN, committedLSN)
					}
					if sErr == nil {
						sErr = e.auxSpill.SpillClaims([]spilledClaimEntry{{
							Key:         ck,
							Token:       claimToken,
							ExpiresAtMS: curSpilled.ExpiresAtMS,
							IsReleased:  true,
						}})
					}
					if sErr == nil && releaseLSN > 0 {
						advanceAtomicMax(&e.auxSpillMaxLSN, releaseLSN)
					}
				}
			}
			e.auxSpillMu.Unlock()
			if sErr != nil && !applyStaged && releaseLSN > 0 {
				e.awaitClaimReleaseCommit(ck, claimToken, releaseLSN)
			}
			return sErr
		}
	}
	if !applyStaged && useWAL && e.hasPendingParkedClaim(ck, claimToken) {
		e.walCkptMu.RLock()
		sa, sErr := e.stageWAL(nil, runID, wal.RecReleaseFinalization, encodeWALReleaseFinalization(ck, claimToken))
		var releaseLSN uint64
		if sErr == nil {
			releaseLSN = sa.LSN()
			e.addPendingClaimRelease(releaseLSN)
		}
		e.walCkptMu.RUnlock()
		if sErr != nil {
			return sErr
		}
		wErr := e.finishWAL(relCtx, nil, sa)
		e.awaitClaimReleaseCommit(ck, claimToken, releaseLSN)
		e.removePendingClaimRelease(releaseLSN)
		return wErr
	}
	return nil
}

func (e *Engine) addPendingClaimRelease(lsn uint64) {
	if lsn == 0 {
		return
	}
	e.pendingClaimReleaseMu.Lock()
	e.pendingClaimReleases[lsn]++
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) removePendingClaimRelease(lsn uint64) {
	if lsn == 0 {
		return
	}
	e.pendingClaimReleaseMu.Lock()
	e.removePendingClaimReleaseLocked(lsn)
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) removePendingClaimReleaseLocked(lsn uint64) {
	if lsn == 0 {
		return
	}
	if n := e.pendingClaimReleases[lsn]; n <= 1 {
		delete(e.pendingClaimReleases, lsn)
	} else {
		e.pendingClaimReleases[lsn] = n - 1
	}
	if e.claimReleaseWaitCh != nil {
		close(e.claimReleaseWaitCh)
		e.claimReleaseWaitCh = nil
	}
}

func (e *Engine) recordSpillingClaimRelease(ck claimKey, token, lsn uint64) {
	if lsn == 0 {
		return
	}
	k := claimReleaseKey{ck: ck, token: token}
	e.pendingClaimReleaseMu.Lock()
	if e.spillingReleaseLSNs == nil {
		e.spillingReleaseLSNs = make(map[claimReleaseKey]uint64)
	}
	if prev, ok := e.spillingReleaseLSNs[k]; ok {
		if lsn < prev {
			e.removePendingClaimReleaseLocked(prev)
			e.spillingReleaseLSNs[k] = lsn
			e.pendingClaimReleases[lsn]++
		}
	} else {
		e.spillingReleaseLSNs[k] = lsn
		e.pendingClaimReleases[lsn]++
	}
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) clearSpillingClaimRelease(ck claimKey, token uint64) {
	k := claimReleaseKey{ck: ck, token: token}
	e.pendingClaimReleaseMu.Lock()
	if lsn, ok := e.spillingReleaseLSNs[k]; ok {
		delete(e.spillingReleaseLSNs, k)
		e.removePendingClaimReleaseLocked(lsn)
	}
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) clearSpillingClaimReleases(overrides []spilledClaimEntry) {
	if len(overrides) == 0 {
		return
	}
	e.pendingClaimReleaseMu.Lock()
	for _, ov := range overrides {
		k := claimReleaseKey{ck: ov.Key, token: ov.Token}
		if lsn, ok := e.spillingReleaseLSNs[k]; ok {
			delete(e.spillingReleaseLSNs, k)
			e.removePendingClaimReleaseLocked(lsn)
		}
	}
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) maxSpillingClaimReleaseLSN(overrides []spilledClaimEntry) uint64 {
	if len(overrides) == 0 {
		return 0
	}
	var maxLSN uint64
	e.pendingClaimReleaseMu.Lock()
	for _, ov := range overrides {
		if lsn := e.spillingReleaseLSNs[claimReleaseKey{ck: ov.Key, token: ov.Token}]; lsn > maxLSN {
			maxLSN = lsn
		}
	}
	e.pendingClaimReleaseMu.Unlock()
	return maxLSN
}

func (e *Engine) hasPendingClaimReleaseOverrideLSNLocked(lsn uint64) bool {
	for _, ov := range e.pendingClaimReleaseOverrides {
		if ov.walLSN == lsn {
			return true
		}
	}
	return false
}

// awaitClaimReleaseCommit records a release record above the commit point,
// from a replay or from a release whose wait ended before the commit, for
// applyCommittedClaimReleases, and pins the record in the WAL.
// without the pin, a WAL reclaim after the commit can remove the record before
// the release reaches the claim table and the aux spill store.
func (e *Engine) awaitClaimReleaseCommit(ck claimKey, token, lsn uint64) {
	e.pendingClaimReleaseMu.Lock()
	defer e.pendingClaimReleaseMu.Unlock()
	if _, ok := e.claimReleasesAwaitingCommit[lsn]; ok {
		return
	}
	if e.claimReleasesAwaitingCommit == nil {
		e.claimReleasesAwaitingCommit = make(map[uint64]awaitingClaimOp)
	}
	e.claimReleasesAwaitingCommit[lsn] = awaitingClaimOp{
		key: claimReleaseKey{
			ck:    ck,
			token: token,
		},
	}
	e.pendingClaimReleases[lsn]++
}

// awaitClaimReplayCommit records a replayed re-claim above the commit point
// that targets a key with an active committed claim or pending release, and
// pins the record in the WAL until applyCommittedClaimReleases installs it.
func (e *Engine) awaitClaimReplayCommit(ck claimKey, token uint64, expiresAtMS int64, lsn uint64) {
	e.claims.advanceNextToken(token)
	e.pendingClaimReleaseMu.Lock()
	defer e.pendingClaimReleaseMu.Unlock()
	if _, ok := e.claimReleasesAwaitingCommit[lsn]; ok {
		return
	}
	if e.claimReleasesAwaitingCommit == nil {
		e.claimReleasesAwaitingCommit = make(map[uint64]awaitingClaimOp)
	}
	e.claimReleasesAwaitingCommit[lsn] = awaitingClaimOp{
		key: claimReleaseKey{
			ck:    ck,
			token: token,
		},
		expiresAtMS: expiresAtMS,
		isClaim:     true,
	}
	e.pendingClaimReleases[lsn]++
}

func (e *Engine) hasAwaitingClaimOpBefore(ck claimKey, lsn uint64) bool {
	if lsn == 0 {
		return false
	}
	e.pendingClaimReleaseMu.Lock()
	defer e.pendingClaimReleaseMu.Unlock()
	for opLSN, op := range e.claimReleasesAwaitingCommit {
		if op.key.ck == ck && opLSN < lsn {
			return true
		}
	}
	return false
}

func (e *Engine) hasPendingParkedClaim(ck claimKey, token uint64) bool {
	e.pendingClaimReleaseMu.Lock()
	defer e.pendingClaimReleaseMu.Unlock()
	var (
		maxClaimLSN   uint64
		maxReleaseLSN uint64
		hasClaim      bool
	)
	for opLSN, op := range e.claimReleasesAwaitingCommit {
		if op.key.ck != ck || op.key.token != token {
			continue
		}
		if op.isClaim {
			if !hasClaim || opLSN > maxClaimLSN {
				maxClaimLSN = opLSN
				hasClaim = true
			}
		} else if opLSN > maxReleaseLSN {
			maxReleaseLSN = opLSN
		}
	}
	return hasClaim && maxClaimLSN > maxReleaseLSN
}

func (e *Engine) hasCommittedClaimReleases() bool {
	commitTracking := e.commitTrackingEnabled.Load()
	committed := e.committedLSN.Load()
	e.pendingClaimReleaseMu.Lock()
	defer e.pendingClaimReleaseMu.Unlock()
	if len(e.pendingClaimReleaseOverrides) > 0 {
		return true
	}
	for lsn := range e.claimReleasesAwaitingCommit {
		if !commitTracking || lsn <= committed {
			return true
		}
	}
	return false
}

func (e *Engine) retainFailedClaimReleaseOverrides(overrides []spilledClaimEntry) {
	if len(overrides) == 0 {
		return
	}
	e.pendingClaimReleaseMu.Lock()
	if e.pendingClaimReleaseOverrides == nil {
		e.pendingClaimReleaseOverrides = make(map[claimReleaseKey]pendingClaimReleaseOverride, len(overrides))
	}
	for _, ov := range overrides {
		k := claimReleaseKey{ck: ov.Key, token: ov.Token}
		lsn := e.spillingReleaseLSNs[k]
		delete(e.spillingReleaseLSNs, k)
		if prev, exists := e.pendingClaimReleaseOverrides[k]; exists {
			if lsn > 0 {
				if prev.walLSN == 0 {
					// Transfer the WAL pin from spillingReleaseLSNs.
				} else if lsn < prev.walLSN {
					e.removePendingClaimReleaseLocked(prev.walLSN)
				} else {
					e.removePendingClaimReleaseLocked(lsn)
					lsn = prev.walLSN
				}
			} else {
				lsn = prev.walLSN
			}
		}
		e.pendingClaimReleaseOverrides[k] = pendingClaimReleaseOverride{
			entry: spilledClaimEntry{
				Key:         ov.Key,
				Token:       ov.Token,
				ExpiresAtMS: ov.ExpiresAtMS,
				IsReleased:  true,
			},
			walLSN: lsn,
		}
	}
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) hasPendingClaimReleaseOverrides() bool {
	e.pendingClaimReleaseMu.Lock()
	has := len(e.pendingClaimReleaseOverrides) > 0
	e.pendingClaimReleaseMu.Unlock()
	return has
}

func (e *Engine) drainPendingClaimReleaseOverrides() error {
	if !e.hasPendingClaimReleaseOverrides() {
		return nil
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	e.auxSpillMu.Lock()
	defer e.auxSpillMu.Unlock()
	return e.drainPendingClaimReleaseOverridesLocked()
}

// drainPendingClaimReleaseOverridesLocked retries any IsReleased:true overrides
// whose previous SpillClaims write failed after IsReleased:false was persisted.
// Caller must hold e.lifecycleMu.RLock and e.auxSpillMu.Lock().
func (e *Engine) drainPendingClaimReleaseOverridesLocked() error {
	if e.auxSpill == nil {
		return nil
	}
	e.pendingClaimReleaseMu.Lock()
	if len(e.pendingClaimReleaseOverrides) == 0 {
		e.pendingClaimReleaseMu.Unlock()
		return nil
	}
	batch := make([]pendingClaimReleaseOverride, 0, len(e.pendingClaimReleaseOverrides))
	for _, ov := range e.pendingClaimReleaseOverrides {
		batch = append(batch, ov)
	}
	e.pendingClaimReleaseMu.Unlock()

	var (
		toWrite []spilledClaimEntry
		maxLSN  uint64
	)
	for _, ov := range batch {
		if !e.auxSpill.MayContainClaim(ov.entry.Key, 0) {
			continue
		}
		curSpilled, curFound, err := e.auxSpill.LookupClaim(ov.entry.Key, 0)
		if err != nil {
			return err
		}
		if curFound && curSpilled.Token == ov.entry.Token {
			toWrite = append(toWrite, spilledClaimEntry{
				Key:         ov.entry.Key,
				Token:       ov.entry.Token,
				ExpiresAtMS: curSpilled.ExpiresAtMS,
				IsReleased:  true,
			})
			if ov.walLSN > maxLSN {
				maxLSN = ov.walLSN
			}
		}
	}
	if len(toWrite) > 0 {
		if e.commitTrackingEnabled.Load() && maxLSN > 0 {
			if err := e.persistCommittedBeforeAuxWrite(maxLSN, e.committedLSN.Load()); err != nil {
				return err
			}
		}
		if err := e.auxSpill.SpillClaims(toWrite); err != nil {
			return err
		}
		if maxLSN > 0 {
			advanceAtomicMax(&e.auxSpillMaxLSN, maxLSN)
		}
	}

	e.pendingClaimReleaseMu.Lock()
	for _, ov := range batch {
		k := claimReleaseKey{ck: ov.entry.Key, token: ov.entry.Token}
		if cur, ok := e.pendingClaimReleaseOverrides[k]; ok {
			delete(e.pendingClaimReleaseOverrides, k)
			if cur.walLSN > 0 {
				e.removePendingClaimReleaseLocked(cur.walLSN)
			}
		}
	}
	e.pendingClaimReleaseMu.Unlock()

	for _, ov := range batch {
		cst := e.claims.stripeFor(ov.entry.Key)
		cst.mu.Lock()
		if !e.claims.closed.Load() && len(cst.slots) > 0 {
			if slot := cst.findSlotLocked(ov.entry.Key); slot != NilSlot {
				cur := &cst.slots[slot]
				if cur.occupied && cur.keyDigest == ov.entry.Key && cur.token == ov.entry.Token && cur.released && !cur.spilling && cur.overridePending == 0 {
					cst.freeSlotLocked(slot)
				}
			}
		}
		cst.mu.Unlock()
	}
	return nil
}

// applyCommittedClaimReleases applies each pending release or re-claim in
// claimReleasesAwaitingCommit whose record committed, in ascending WAL LSN
// order.  the caller must not hold lifecycleMu.
func (e *Engine) applyCommittedClaimReleases() error {
	e.applyClaimReleasesMu.Lock()
	defer e.applyClaimReleasesMu.Unlock()

	if err := e.drainPendingClaimReleaseOverrides(); err != nil {
		return err
	}

	for {
		commitTracking := e.commitTrackingEnabled.Load()
		committed := e.committedLSN.Load()
		var (
			nextLSN uint64
			nextOp  awaitingClaimOp
			found   bool
		)
		e.pendingClaimReleaseMu.Lock()
		for lsn, op := range e.claimReleasesAwaitingCommit {
			if (!commitTracking || lsn <= committed) && (!found || lsn < nextLSN) {
				nextLSN = lsn
				nextOp = op
				found = true
			}
		}
		e.pendingClaimReleaseMu.Unlock()
		if !found {
			return nil
		}

		// Keep nextLSN in claimReleasesAwaitingCommit until after apply finishes
		// so concurrent readers (hasAwaitingClaimOpBefore, hasPendingParkedClaim)
		// still observe the parked op and never reorder or drop a racing op.
		sim.BuggifyYield("engine.apply_committed_claim.before_apply")

		var (
			err      error
			deferred bool
			dropped  bool
		)
		if nextOp.isClaim {
			e.lifecycleMu.RLock(0)
			if e.closed.Load() {
				err = ErrEngineClosed
			} else {
				e.pendingClaimReleaseMu.Lock()
				_, stillPresent := e.claimReleasesAwaitingCommit[nextLSN]
				e.pendingClaimReleaseMu.Unlock()
				if !stillPresent {
					dropped = true
				} else {
					deferred, err = e.replayClaimWithSpillChecked(nextOp.key.ck, nextOp.key.token, nextOp.expiresAtMS, nextLSN)
				}
			}
			e.lifecycleMu.RUnlock(0)
		} else {
			// a parked re-claim installs its claim without releasePending.
			// without the mark, the release of that claim does nothing.
			e.lifecycleMu.RLock(0)
			if e.closed.Load() {
				err = ErrEngineClosed
			} else {
				e.pendingClaimReleaseMu.Lock()
				_, stillPresent := e.claimReleasesAwaitingCommit[nextLSN]
				e.pendingClaimReleaseMu.Unlock()
				if !stillPresent {
					dropped = true
				} else {
					e.claims.replayRelease(nextOp.key.ck, nextOp.key.token, true)
				}
			}
			e.lifecycleMu.RUnlock(0)
			if err == nil && !dropped {
				staged := stagedWAL{sa: wal.StagedAppend{LSN: nextLSN}}
				err = e.releaseFinalizationOnce(context.Background(), ulid.ULID{}, nextOp.key.ck, nextOp.key.token, &staged)
			}
		}
		if err != nil {
			// Keep nextLSN in claimReleasesAwaitingCommit and pendingClaimReleases
			// so the next call retries it cleanly.
			return err
		}
		if deferred || dropped {
			continue
		}
		e.pendingClaimReleaseMu.Lock()
		if _, ok := e.claimReleasesAwaitingCommit[nextLSN]; ok {
			delete(e.claimReleasesAwaitingCommit, nextLSN)
			e.removePendingClaimReleaseLocked(nextLSN)
		}
		e.pendingClaimReleaseMu.Unlock()
	}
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
func (e *Engine) stageStepAndStackLocked(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte, hint uint32) (*stagedStepAppend, error) {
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
		tmp, err := promoteInlineSteps(e.alloc, headChunk, hdr, 1, hint)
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

		sh, off, fLen, err := appendFramedStep(e.alloc, &tmp, stepID, data, hint)
		if err != nil {
			cleanupTmp()
			return nil, err
		}
		if err := appendStackID(e.alloc, &tmp, stepID, hint); err != nil {
			cleanupTmp()
			return nil, err
		}
		var sFlags uint32
		if maybeInboxPayload(data) {
			sFlags |= stepDirFlagMaybeInbox
		}
		if _, err := stepDirInsertInto(e.alloc, tmp.StepDirHandle, tmp.StepDirCap, stepDirEntry{
			Hash:       stepIDHash(stepID),
			Handle:     sh,
			Offset:     off,
			FrameLen:   fLen,
			StackIndex: tmp.StackCount - 1,
			Flags:      sFlags,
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

	dirH, dirCap, oldDirH, dirAllocated, err := prepareStepDirCapacity(e.alloc, hdr, 1, hint)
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

	sh, off, fLen, err := appendFramedStep(e.alloc, hdr, stepID, data, hint)
	if err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.newStepHandle = sh
	s.stepAppended = true

	if err := appendStackID(e.alloc, hdr, stepID, hint); err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.stackAppended = true

	var sFlags uint32
	if maybeInboxPayload(data) {
		sFlags |= stepDirFlagMaybeInbox
	}
	pos, err := stepDirInsertInto(e.alloc, dirH, dirCap, stepDirEntry{
		Hash:       stepIDHash(stepID),
		Handle:     sh,
		Offset:     off,
		FrameLen:   fLen,
		StackIndex: hdr.StackCount - 1,
		Flags:      sFlags,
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

func (e *Engine) appendStepAndStackLocked(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte, hint uint32) error {
	staged, err := e.stageStepAndStackLocked(headChunk, hdr, stepID, data, hint)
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

func (e *Engine) loadMetadataLocked(headHandle SlabHandle, omitStackAndMetrics bool, hint uint32) (statev2.Metadata, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return statev2.Metadata{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return statev2.Metadata{}, err
	}

	cfg := statev2.Config{
		FunctionVersion: int(hdr.FunctionVersion),
		RequestVersion:  int(hdr.RequestVersion),
		HasAI:           hdr.Flags&hdrFlagHasAI != 0,
		ForceStepPlan:   hdr.Flags&hdrFlagForceStepPlan != 0,
	}
	if hdr.Flags&hdrFlagStartedAtSet != 0 {
		cfg.StartedAt = time.UnixMilli(hdr.StartedAtMS).UTC()
	}
	if hdr.Flags&hdrFlagScheduledAtSet != 0 {
		cfg.ScheduledAt = time.UnixMilli(hdr.ScheduledAtMS).UTC()
	}

	var auxBytes []byte
	if hdr.MetaAuxHandle != InvalidHandle {
		auxBytes, err = readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return statev2.Metadata{}, err
		}
	} else if hdr.InlineMetaAuxLen > 0 {
		auxBytes = headChunk[hotRunHeaderSize : hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]
	}
	if len(auxBytes) > 0 {
		if err := decodeMetaAux(auxBytes, &cfg); err != nil {
			return statev2.Metadata{}, err
		}
	}
	statev2.InitConfig(&cfg)

	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      hdr.RunID,
			FunctionID: hdr.FunctionID,
			Tenant: statev2.Tenant{
				AppID:     hdr.AppID,
				EnvID:     hdr.EnvID,
				AccountID: hdr.AccountID,
			},
		},
		Config: cfg,
		Metrics: statev2.RunMetrics{
			StateSize:          int(hdr.StateSize),
			EventSize:          int(hdr.EventSize),
			StepCount:          int(hdr.StepCount),
			MetadataSize:       int(hdr.MetadataSize),
			MetadataSizeLoaded: int(hdr.MetadataSize),
		},
	}

	if omitStackAndMetrics {
		md.Stack = nil
		md.Metrics.StepCount = 0
		md.Metrics.StateSize = 0
	} else {
		stack, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		if err != nil {
			return statev2.Metadata{}, err
		}
		md.Stack = stack
	}
	return md, nil
}

func (e *Engine) loadEventsLocked(headHandle SlabHandle, hint uint32) ([]json.RawMessage, error) {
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

func (e *Engine) loadMergedStepsLocked(headHandle SlabHandle, hint uint32) (map[string]json.RawMessage, error) {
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
	out := make(map[string]json.RawMessage, initCap)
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

func (e *Engine) buildStateLocked(headHandle SlabHandle, hint uint32) (statev2.State, error) {
	md, err := e.loadMetadataLocked(headHandle, false, hint)
	if err != nil {
		return statev2.State{}, err
	}
	evts, err := e.loadEventsLocked(headHandle, hint)
	if err != nil {
		return statev2.State{}, err
	}
	steps, err := e.loadMergedStepsLocked(headHandle, hint)
	if err != nil {
		return statev2.State{}, err
	}
	return statev2.State{
		Metadata: md,
		Events:   evts,
		Steps:    steps,
	}, nil
}

func (e *Engine) buildStateForEntryLocked(ent *RunIndexEntry, hint uint32) (statev2.State, error) {
	headH, _, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return statev2.State{}, err
	}
	return e.buildStateLocked(headH, hint)
}

func (e *Engine) extractIdemInfoForEntryLocked(ent *RunIndexEntry, _ statev2.ID, hint uint32) (runIdemInfo, error) {
	headH := SlabHandle(ent.HotHandle)
	if headH == InvalidHandle {
		return runIdemInfo{}, nil
	}
	return e.extractIdemInfoLocked(headH, hint)
}

// extractIdemInfoLocked reads opaque local/global TTL key metadata and
// isMigrated from a record's HeadChunk without decoding JSON config fields.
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
		auxBytes, err = readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return runIdemInfo{}, err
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
		info.prevLocalKeys = auxKeys.PrevLocalKeys
		info.globalKey = auxKeys.GlobalKey
		info.prevGlobalKeys = auxKeys.PrevGlobalKeys
		info.idemExpiresAtMS = auxKeys.IdemExpiresAtMS
	}
	return info, nil
}

func key128SlicesEqual(a, b []statestore.Key128) bool {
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

func globalKeySlicesEqual(a, b []statestore.GlobalKeyRef) bool {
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

func runIdemInfoKeysEqual(a, b runIdemInfo) bool {
	return key128SlicesEqual(a.localKeys, b.localKeys) &&
		key128SlicesEqual(a.prevLocalKeys, b.prevLocalKeys) &&
		sameGlobalKey(a.globalKey, b.globalKey) &&
		globalKeySlicesEqual(a.prevGlobalKeys, b.prevGlobalKeys)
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

func (e *Engine) loadInboxLocked(hdr *hotRunHeader, hint uint32) (*storedInboxState, error) {
	if hdr.InboxHandle == InvalidHandle {
		return newStoredInboxState(), nil
	}
	buf, err := readBlobChain(e.alloc, hdr.InboxHandle, hint)
	if err != nil {
		return nil, err
	}
	return decodeInboxState(buf)
}

func (e *Engine) stageInboxLocked(ist *storedInboxState, hint uint32) (SlabHandle, error) {
	encoded, err := encodeInboxState(ist)
	if err != nil {
		return InvalidHandle, err
	}
	return writeBlobChain(e.alloc, encoded, hint)
}

func (e *Engine) inboxCutLocked(headChunk []byte, hdr *hotRunHeader, inbox, seen string, maxCount *int, hint uint32) (string, error) {
	if hdr.StackCount == 0 {
		return "", nil
	}

	// Fast L1-cache path when steps are stored inline inside HeadChunk.
	if hdr.isStepsInline() && hdr.InlineStepsLen > 0 {
		type inlineFrame struct {
			id    string
			frame []byte
			data  []byte
		}
		var frames [inlineMaxSteps]inlineFrame
		n := 0
		buf := inlineStepsSlice(headChunk, hdr)
		off := 0
		for off < len(buf) {
			if n >= inlineMaxSteps || off+stepFrameOverhead > len(buf) {
				return "", ErrCorruptFrame
			}
			idLen := int(binary.LittleEndian.Uint16(buf[off : off+2]))
			if off+stepFrameOverhead+idLen > len(buf) {
				return "", ErrCorruptFrame
			}
			dataLen := uint64(binary.LittleEndian.Uint32(buf[off+2+idLen : off+6+idLen]))
			fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
			if uint64(off)+fLen > uint64(len(buf)) {
				return "", ErrCorruptFrame
			}
			frames[n] = inlineFrame{
				id:    string(buf[off+2 : off+2+idLen]),
				frame: buf[off : off+int(fLen)],
				data:  buf[off+6+idLen : off+6+idLen+int(dataLen)],
			}
			n++
			off += int(fLen)
		}
		startIdx := 0
		if seen != "" {
			for i := n - 1; i >= 0; i-- {
				if frames[i].id == seen {
					startIdx = i + 1
					break
				}
			}
		}
		checkInline := func(idx int) (bool, error) {
			if !maybeInboxPayload(frames[idx].data) {
				return false, nil
			}
			_, verifiedData, err := decodeAndVerifyFrame(frames[idx].frame)
			if err != nil {
				return false, err
			}
			return isInboxMessageStep(verifiedData, inbox), nil
		}
		if maxCount == nil {
			for i := n - 1; i >= startIdx; i-- {
				ok, err := checkInline(i)
				if err != nil {
					return "", err
				}
				if ok {
					return frames[i].id, nil
				}
			}
			return "", nil
		}
		if *maxCount <= 0 {
			return "", nil
		}
		last := ""
		count := 0
		for i := startIdx; i < n; i++ {
			ok, err := checkInline(i)
			if err != nil {
				return "", err
			}
			if ok {
				last = frames[i].id
				count++
				if count >= *maxCount {
					return last, nil
				}
			}
		}
		return last, nil
	}

	stack, err := e.readStackFromHeadLocked(headChunk, hdr, hint)
	if err != nil {
		return "", err
	}
	startIdx := 0
	if seen != "" {
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i] == seen {
				startIdx = i + 1
				break
			}
		}
	}

	checkInbox := func(sid string) (bool, error) {
		slot, found, err := stepDirLookup(e.alloc, hdr, sid, hint)
		if err != nil || !found {
			return false, err
		}
		if slot.Flags&stepDirFlagMaybeInbox == 0 {
			return false, nil
		}
		_, data, err := readStepFrame(e.alloc, slot.Handle, slot.Offset, slot.FrameLen, hint)
		if err != nil {
			return false, err
		}
		return isInboxMessageStep(data, inbox), nil
	}

	if maxCount == nil {
		for i := len(stack) - 1; i >= startIdx; i-- {
			ok, err := checkInbox(stack[i])
			if err != nil {
				return "", err
			}
			if ok {
				return stack[i], nil
			}
		}
		return "", nil
	}
	if *maxCount <= 0 {
		return "", nil
	}
	last := ""
	count := 0
	for i := startIdx; i < len(stack); i++ {
		ok, err := checkInbox(stack[i])
		if err != nil {
			return "", err
		}
		if ok {
			last = stack[i]
			count++
			if count >= *maxCount {
				return last, nil
			}
		}
	}
	return last, nil
}

func encodeInboxCutValue(cut string) []byte {
	if cut == "" {
		return []byte(`{"cut":null}`)
	}
	val, _ := json.Marshal(struct {
		Cut string `json:"cut"`
	}{Cut: cut})
	return val
}

func (e *Engine) syncIndexEntry(hdr *hotRunHeader, ent *RunIndexEntry, nowSec uint32) {
	ent.StateSize = hdr.StateSize
	ent.StepCount = satUint16(hdr.StepCount)
	ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
	ent.DeferCount = satUint8(uint32(hdr.DeferCount))
	ent.PendingCount = satUint8(uint32(hdr.PendingCount))
	ent.Flags = indexFlagsFromHeader(hdr)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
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

func clampInt16Cache(v int64) uint16 {
	if v < math.MinInt16 {
		return 0x8000 // two's-complement int16(math.MinInt16)
	}
	if v > math.MaxInt16 {
		return uint16(math.MaxInt16)
	}
	return uint16(int16(v))
}

func clampUint32Cache(v int64) uint32 {
	if v <= 0 {
		return 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func indexFlagsFromHeader(hdr *hotRunHeader) uint8 {
	var f uint8
	if hdr.Flags&hdrFlagHasAI != 0 {
		f |= FlagHasAI
	}
	if hdr.Flags&hdrFlagForceStepPlan != 0 {
		f |= FlagForceStepPlan
	}
	if hdr.Flags&hdrFlagStartedAtSet != 0 {
		f |= FlagStartedAtSet
	}
	if hdr.DeferCount > 0 {
		f |= FlagHasDefers
	}
	if hdr.InboxHandle != InvalidHandle {
		f |= FlagHasInbox
	}
	return f
}

func startedAtDeltaSec(runID ulid.ULID, startedAtMS int64, set bool) uint32 {
	if !set || startedAtMS <= 0 {
		return 0
	}
	runSec := runID.Time() / 1000
	startSec := uint64(startedAtMS / 1000)
	if startSec <= runSec {
		return 0
	}
	diff := startSec - runSec
	if diff > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(diff)
}

func satUint16(v uint32) uint16 {
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

func satUint8(v uint32) uint8 {
	if v > math.MaxUint8 {
		return math.MaxUint8
	}
	return uint8(v)
}

func cloneInboxWait(w statev2.InboxWait) statev2.InboxWait {
	out := w
	if w.Batch != nil {
		b := *w.Batch
		if b.Max != nil {
			m := *b.Max
			b.Max = &m
		}
		out.Batch = &b
	}
	if w.MaxAttempts != nil {
		ma := *w.MaxAttempts
		out.MaxAttempts = &ma
	}
	return out
}

// cloneMetadata returns a deep-cloned Metadata with Config initialized via
// statev2.InitConfig so callers invoking Config.EventID() never panic.
func cloneMetadata(md statev2.Metadata) statev2.Metadata {
	out := statev2.Metadata{
		ID: md.ID,
		Metrics: statev2.RunMetrics{
			StateSize:          md.Metrics.StateSize,
			EventSize:          md.Metrics.EventSize,
			StepCount:          md.Metrics.StepCount,
			MetadataSize:       md.Metrics.MetadataSize,
			MetadataSizeLoaded: md.Metrics.MetadataSizeLoaded,
		},
	}
	if md.Stack != nil {
		out.Stack = append([]string{}, md.Stack...)
	}
	cfg := statev2.Config{
		FunctionVersion: md.Config.FunctionVersion,
		SpanID:          md.Config.SpanID,
		StartedAt:       md.Config.StartedAt,
		ScheduledAt:     md.Config.ScheduledAt,
		RequestVersion:  md.Config.RequestVersion,
		Idempotency:     md.Config.Idempotency,
		HasAI:           md.Config.HasAI,
		ForceStepPlan:   md.Config.ForceStepPlan,
	}
	if md.Config.BatchID != nil {
		b := *md.Config.BatchID
		cfg.BatchID = &b
	}
	if md.Config.EventIDs != nil {
		cfg.EventIDs = append([]ulid.ULID{}, md.Config.EventIDs...)
	}
	if md.Config.ReplayID != nil {
		r := *md.Config.ReplayID
		cfg.ReplayID = &r
	}
	if md.Config.OriginalRunID != nil {
		o := *md.Config.OriginalRunID
		cfg.OriginalRunID = &o
	}
	if md.Config.PriorityFactor != nil {
		p := *md.Config.PriorityFactor
		cfg.PriorityFactor = &p
	}
	if md.Config.CustomConcurrencyKeys != nil {
		cfg.CustomConcurrencyKeys = append([]statev2.CustomConcurrency{}, md.Config.CustomConcurrencyKeys...)
	}
	if md.Config.Semaphores != nil {
		cfg.Semaphores = append(md.Config.Semaphores[:0:0], md.Config.Semaphores...)
	}
	if md.Config.Context != nil {
		if raw, err := json.Marshal(md.Config.Context); err == nil {
			var cp map[string]any
			if err := json.Unmarshal(raw, &cp); err == nil {
				cfg.Context = cp
			}
		}
	}
	statev2.InitConfig(&cfg)
	out.Config = cfg
	return out
}

// tombstoneState returns a cloned Metadata with ID.RunID set to origRunID and
// Config initialized via statev2.InitConfig so callers invoking Config.EventID()
// on ErrIdentifierTombstone never panic.
func tombstoneState(md statev2.Metadata, origRunID ulid.ULID) statev2.State {
	out := cloneMetadata(md)
	out.ID.RunID = origRunID
	return statev2.State{Metadata: out}
}
