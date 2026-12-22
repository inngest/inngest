package cluster

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/oklog/ulid/v2"
)

const (
	defaultNodeReportInterval           = 300 * time.Millisecond
	defaultIdemTombstoneAttempts        = 20
	defaultIdemTombstoneInitialBackoff  = 25 * time.Millisecond
	defaultIdemTombstoneMaxBackoff      = 2 * time.Second
	defaultIdemTombstoneWorkersPerShard = 8
	defaultIdemTombstoneShardQueue      = 4096
	defaultIdemTombstoneMaxLanes        = 64
	minTableRefreshInterval             = 250 * time.Millisecond
	// idemRecoveryReemitWindow is how far back a Run shard primary resends Idem
	// tombstones when an Idem shard gets a new primary or term.
	idemRecoveryReemitWindow      = 10 * time.Minute
	defaultWALReclaimInterval     = 30 * time.Second
	defaultFastWALReclaimInterval = 2 * time.Second
	defaultShardReclaimTimeout    = 5 * time.Second
	minReconcileRetryBackoff      = 250 * time.Millisecond
	maxReconcileRetryBackoff      = 2 * time.Second
	defaultCatchupInitialBackoff  = 100 * time.Millisecond
	defaultCatchupMaxBackoff      = 5 * time.Second
	defaultTopKSampleRate         = 16

	// DefaultRunMaintInterval is the default background maintenance cadence
	// wired on disk-backed Run shards when NodeConfig.RunMaintInterval == 0.
	DefaultRunMaintInterval = 5 * time.Second

	// DefaultPebbleMaxConcurrentCompactions limits disk work that competes
	// with WAL syncs as the node mounts more shards.
	DefaultPebbleMaxConcurrentCompactions = 4

	// DefaultIdemPebbleCacheBytes is the default shared Pebble block cache size
	// across disk-backed IdemStore shards on a node (128 MiB, covering 4 default
	// Idem shards * 2 * 8 MiB memtables plus 64 MiB block cache).
	DefaultIdemPebbleCacheBytes int64 = 128 << 20

	// DefaultDiskRejectUsedPct is the default disk usage percentage threshold at
	// which primary client writes are rejected with OverloadDiskFull.
	DefaultDiskRejectUsedPct = 90

	// DefaultDiskRecoverUsedPct is the default disk usage percentage threshold
	// below which disk-full rejection clears (hysteresis below reject).
	DefaultDiskRecoverUsedPct = 85

	// DefaultDiskProbeInterval is the default cadence for background disk space
	// probes feeding NodeWALCoordinator's lock-free disk-full latch.
	DefaultDiskProbeInterval = 500 * time.Millisecond

	// DefaultMinFreeDiskBytes is the default minimum free disk headroom floor
	// enforced in production (clusterfx) configurations (2 GiB).
	DefaultMinFreeDiskBytes uint64 = 2 << 30

	// DefaultMaxConcurrentCatchups sets the limit for each catchup pool
	// when NodeConfig.MaxConcurrentCatchups is zero.
	DefaultMaxConcurrentCatchups = 4

	// DefaultStuckFenceEscalateAfter is the default time a fenced follower can
	// go without WAL checkpoint progress.  after it, a follower outside InSync
	// that heard from its primary within the lease TTL needs catchup and
	// releases its shared WAL segments, and an InSync follower reports
	// ShardReport.Stuck.
	DefaultStuckFenceEscalateAfter = 10 * time.Minute

	// DefaultStuckFenceEscalateMinBytes is the lowest default byte trigger of a
	// fenced follower.  the default trigger is 10% of the free space on the WAL
	// disk, clamped to [DefaultStuckFenceEscalateMinBytes,
	// DefaultStuckFenceEscalateMaxBytes].  the byte trigger escalates a follower
	// outside InSync also when its primary is silent.
	DefaultStuckFenceEscalateMinBytes int64 = 2 << 30

	// DefaultStuckFenceEscalateMaxBytes is the highest default byte trigger of a
	// fenced follower (16 GiB).
	DefaultStuckFenceEscalateMaxBytes int64 = 16 << 30

	// DefaultWALSoftWatermarkMaxBytes is the recovery-time ceiling for the
	// auto-derived node-wide WAL soft byte watermark (4 GiB) so crash-recovery
	// WAL replay stays bounded to a few GiB even on multi-TiB NVMe volumes.
	DefaultWALSoftWatermarkMaxBytes int64 = 4 << 30
)

func defaultMountConcurrency() int {
	return min(8, max(runtime.GOMAXPROCS(0), 2))
}

// ValidateRunIndexBudget verifies that the combined initial off-heap RunIndex
// mmap footprint for replicasPerNode mounted Run shards (configured with
// maxRuns and numSprigs in growable budget mode) fits within budgetBytes. A
// zero budgetBytes disables the check.
func ValidateRunIndexBudget(budgetBytes int64, maxRuns, numSprigs, replicasPerNode int) error {
	return ValidateRunIndexBudgetWithInitial(budgetBytes, maxRuns, 0, numSprigs, replicasPerNode)
}

// ValidateRunIndexBudgetWithInitial verifies that the combined initial off-heap
// RunIndex mmap footprint for replicasPerNode mounted Run shards (configured
// with maxRuns, initialRuns, and numSprigs in growable budget mode) fits within
// budgetBytes. A zero budgetBytes disables the check.
//
// it also rejects a footprint at or above the soft watermark of the budget.
// such a node rejects every create that needs a new sprig page from startup,
// so its run index never grows.
func ValidateRunIndexBudgetWithInitial(budgetBytes int64, maxRuns, initialRuns, numSprigs, replicasPerNode int) error {
	return validateRunIndexBudget(budgetBytes, maxRuns, initialRuns, numSprigs, replicasPerNode, engine.DefaultRunIndexSoftWatermarkPermille)
}

// validateRunIndexBudget rejects an initial run index footprint above
// budgetBytes, or at or above limitPermille of budgetBytes when limitPermille
// is below 1000.
func validateRunIndexBudget(budgetBytes int64, maxRuns, initialRuns, numSprigs, replicasPerNode int, limitPermille int64) error {
	if budgetBytes < 0 || maxRuns < 0 || initialRuns < 0 || numSprigs < 0 || replicasPerNode < 0 {
		return fmt.Errorf("cluster: run index budget arguments must be non-negative: %w", statestore.ErrInvalidArg)
	}
	if budgetBytes == 0 || replicasPerNode == 0 {
		return nil
	}
	perReplica, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs)
	if err != nil {
		return fmt.Errorf("cluster: estimate run index bytes: %v: %w", err, statestore.ErrInvalidArg)
	}
	if perReplica > 0 && int64(replicasPerNode) > math.MaxInt64/perReplica {
		return fmt.Errorf("cluster: run index budget overflow for %d replicas * %d bytes: %w",
			replicasPerNode, perReplica, statestore.ErrInvalidArg)
	}
	required := int64(replicasPerNode) * perReplica
	if required > budgetBytes {
		return fmt.Errorf("cluster: run index budget %d bytes < required %d bytes (%d replicas * %d bytes): %w",
			budgetBytes, required, replicasPerNode, perReplica, statestore.ErrInvalidArg)
	}
	// limitBytes is ceil(budgetBytes * limitPermille / 1000) without overflow.
	limitBytes := budgetBytes/1000*limitPermille + (budgetBytes%1000*limitPermille+999)/1000
	if limitPermille < 1000 && required >= limitBytes {
		return fmt.Errorf("cluster: initial run index footprint %d bytes (%d replicas * %d bytes) is %.1f%% of run index budget %d bytes, at or above the %.1f%% soft watermark: %w",
			required, replicasPerNode, perReplica, 100*float64(required)/float64(budgetBytes), budgetBytes,
			float64(limitPermille)/10, statestore.ErrInvalidArg)
	}
	return nil
}

// ShardFSFactory constructs isolated FileStore instances for one shard mounted
// on a Node. For ShardKindIdem shards, coldFS and auxFS may be nil.
type ShardFSFactory func(shardID uint32, kind ShardKind) (coldFS, auxFS, catchupFS sys.FileStore, err error)

// NodeConfig configures a storage Node instance.
type NodeConfig struct {
	NodeID string
	Addr   string
	AZ     string
	BootID string
	Voter  bool
	RF     int
	// ShardKinds is the set of shard kinds that this node registers as
	// accepted.  the zero value accepts every kind.
	ShardKinds ShardKindSet

	DataDir        string
	WALDir         string
	WALFS          sys.FileStore
	ShardFSFactory ShardFSFactory
	// InMemory runs the node without WAL, cold storage, or disk snapshots when
	// WALFS, WALDir, and DataDir are all unset. Intended for single-node
	// embedded/dev-server clusters.
	InMemory bool

	Clock       sys.Clock
	Coordinator Coordinator
	Controller  *Controller
	Transport   RPCTransport

	// WALStripes sets the layout for a new WAL directory.  zero and one
	// use the original files.  a restart must use the same layout.
	WALStripes         int
	WALSegmentBytes    int64
	WALDelay           time.Duration
	WALKeepReplayBytes int64
	// WALMaxPendingBytes caps buffered, unflushed shared WAL bytes before
	// primary client writes reject with OverloadWALPending. Zero defaults to
	// DefaultWALMaxPendingBytes (64 MiB); negative disables the cap.
	WALMaxPendingBytes int64
	// MinFreeDiskBytes configures the minimum free disk headroom floor in bytes
	// for disk-space write admission. On direct NodeConfig, disk-space admission
	// is enabled whenever MinFreeDiskBytes > 0 or DiskRejectUsedPct > 0.
	MinFreeDiskBytes uint64
	// DiskRejectUsedPct configures the disk usage percentage [2..99] at which
	// primary client writes reject with OverloadDiskFull. Zero leaves disk
	// admission disabled on direct NodeConfig unless MinFreeDiskBytes > 0 (in
	// which case it defaults to DefaultDiskRejectUsedPct = 90).
	DiskRejectUsedPct int
	// DiskRecoverUsedPct configures the hysteresis recovery percentage
	// (< DiskRejectUsedPct) below which OverloadDiskFull clears. Zero defaults
	// to min(DefaultDiskRecoverUsedPct, max(1, rejectPct-5)) when enabled.
	DiskRecoverUsedPct int
	// DiskProbeInterval controls how often the background disk probe loop
	// refreshes NodeWALCoordinator's lock-free disk-space snapshot. Zero
	// defaults to DefaultDiskProbeInterval (500ms).
	DiskProbeInterval time.Duration
	// DataDirDiskSpaceFn optionally overrides probing free/total disk space
	// for DataDir (used by tests to simulate independent WAL and DataDir
	// volumes). When nil, production probing uses diskSpaceForPath(DataDir)
	// whenever DataDir may reside on a separate mount from the shared WAL.
	DataDirDiskSpaceFn func() (freeBytes, totalBytes uint64, ok bool)

	// Node-wide memory planning and dynamic per-shard cap rebalancing budgets.
	// Zero leaves each dimension unconfigured on direct NodeConfig.
	// NodeRunArenaBudgetBytes, NodeQueueArenaBudgetBytes,
	// NodeQueueFinalizeBudgetBytes, NodeTailBudgetBytes, and
	// NodeStagingBudgetBytes drive live per-shard cap rebalancing on
	// mount/unmount.
	NodeMemoryTotalBytes         int64
	NodeRunArenaBudgetBytes      int64
	NodeQueueArenaBudgetBytes    int64
	NodeQueueFinalizeBudgetBytes int64
	NodeTailBudgetBytes          int64
	NodeStagingBudgetBytes       int64
	// StuckFenceEscalateBytes is the shared WAL bytes a fenced follower can pin
	// before it needs catchup, or reports Stuck while in InSync.  a follower
	// outside InSync needs catchup at this limit also when it has not heard
	// from its primary, so the WAL disk does not fill.  zero uses 10% of the
	// free WAL disk space clamped to [DefaultStuckFenceEscalateMinBytes,
	// DefaultStuckFenceEscalateMaxBytes].  a negative value turns the byte
	// trigger off.
	StuckFenceEscalateBytes int64
	// WALSoftWatermarkBytes overrides the auto-derived node-wide WAL soft byte
	// watermark above which mounted Run shards eagerly cold-flush pinning runs
	// and advance checkpoints. Zero auto-derives from live WAL volume space
	// (capped at DefaultWALSoftWatermarkMaxBytes and half of stuckFenceByteCap);
	// a negative value disables eager WAL-budget flushing on mounted Run shards.
	WALSoftWatermarkBytes int64
	// StuckFenceEscalateAfter is the time a fenced follower can go without WAL
	// checkpoint progress before it needs catchup, or reports Stuck while in
	// InSync.  a follower outside InSync needs catchup at this time only when
	// it heard from its primary within the lease TTL, so the controller can
	// still elect it if the primary failed.  an InSync follower also reports
	// Stuck from the byte trigger only after one tenth of this time, so a
	// short fence for a truncate on a term change is not reported.  zero uses
	// DefaultStuckFenceEscalateAfter, and a negative value turns the time
	// trigger and that minimum off.
	StuckFenceEscalateAfter time.Duration
	LZ4WAL                  bool
	DisableLZ4WAL           bool
	WireLZ4Threshold        int
	ReportInterval          time.Duration

	KeyTTL time.Duration
	// ClaimTTL is deprecated and ignored; durable per-run claim leases were
	// removed from the Run engine.
	ClaimTTL time.Duration

	// Run engine sizing & maintenance configuration. Zero values use engine/node
	// defaults; negative RunMaintInterval explicitly disables background
	// maintenance on Run shards.
	RunMaxRuns          int
	RunIndexSprigs      int
	RunArenaBytes       int
	RunFlushAge         time.Duration
	RunHighWaterMark    float64
	RunMaintInterval    time.Duration
	RunIndexBudgetBytes int64

	EngineOpts []engine.Option

	// PebbleMaxConcurrentCompactions shares one limit across KV, Idem and
	// ColdIndex.  zero uses DefaultPebbleMaxConcurrentCompactions.
	PebbleMaxConcurrentCompactions int
	// PebbleTargetByteDeletionRate sets the target in bytes per second per DB
	// for obsolete SST files.  zero disables pacing.
	PebbleTargetByteDeletionRate int

	// IdemPebbleCacheBytes is the shared Pebble block cache size in bytes across
	// disk-backed ShardKindIdem shards mounted on this node. Zero defaults to
	// DefaultIdemPebbleCacheBytes (128 MiB).
	IdemPebbleCacheBytes int64
	// IdemPebbleMemTableBytes is the per-shard Pebble memtable size in bytes for
	// mounted disk-backed Idem shards. Zero defaults to
	// DefaultIdemPebbleMemTableBytes (8 MiB).
	IdemPebbleMemTableBytes int64
	// IdemMinBlockCacheBytes is the minimum block cache headroom reserved for
	// Idem Pebble SST index/filter/data blocks after accounting for memtables.
	// Zero defaults to DefaultMinIdemBlockCacheBytes (32 MiB).
	IdemMinBlockCacheBytes int64
	// IdemPebbleFS optionally overrides the Pebble VFS for ShardKindIdem shards.
	IdemPebbleFS vfs.FS

	KVUseMemEngine                   bool
	KVPebblePoolDBs                  int
	KVCacheBytes                     int64
	KVSharedCache                    *pebble.Cache
	KVMemTableBytes                  int
	KVMinBlockCacheBytes             int64
	KVOverlayBytes                   int64
	KVOverlayPressureBytes           int64
	KVCommitPersistInterval          time.Duration
	KVCommitPersistMinInterval       time.Duration
	KVSweepInterval                  time.Duration
	KVSweepBatchLimit                int
	KVMaxConcurrentBulkReadsPerShard int
	KVPebbleFS                       vfs.FS

	QueueUseMemCold             bool
	QueueUseMemColdIndex        bool
	QueueColdIndexMemTableBytes int
	QueuePebbleFS               vfs.FS
	// queueColdLogFS overrides the per-partition coldlog FileStore factory for
	// tests so injected faults and files persist across unmount/reopen/restart.
	queueColdLogFS func(groupID uint32) (func(partition.PartitionID) (sys.FileStore, error), func(partition.PartitionID) error)
	// QueueV2 enables the Queue v2 storage engine (QueueGroup, shared
	// pebblepool-queue, node-wide ElasticArenaBudget, and shared coldlog
	// ReadBufferPool). Default false preserves legacy QueueShard behavior.
	QueueV2                     bool
	QueuePebblePoolDBs          int
	QueueDirectColdLeadMS       int64
	QueueMaxSegmentsPerSST      int
	QueueMaxSSTDueSpanMS        int64
	QueueColdLogSegmentBytes    int64
	QueueColdLogSealIdleAge     time.Duration
	QueueReadPoolMaxBytes       int64
	QueueReadPoolMaxTenantBytes int64
	QueueColdLogMaxOpenFDs      int
	QueueSpillPoolNodeMaxBytes  int64
	QueueOverlayBytes           int64
	QueueOverlayPressureBytes   int64
	// QueueArenaMaxBytes caps each mounted queue shard's off-heap user-data
	// arena in bytes (0 = default/unbounded on direct NodeConfig unless
	// NodeQueueArenaBudgetBytes > 0; < 0 = explicit unlimited).
	QueueArenaMaxBytes int64
	// QueueFinalizePoolMaxBytes caps each mounted queue shard's dedicated
	// 64-byte off-heap finalize slab pool (0 = 16 MiB default, < 0 = unlimited).
	QueueFinalizePoolMaxBytes             int64
	QueueDisableColdRunEviction           bool
	QueueColdRunEvictBatchSize            int
	QueueTableOpts                        func(shardID uint32) queueengine.TableOptions
	QueueReadyHubMaxEntries               int
	QueueReadyHubMaxEntriesPerScope       int
	QueueReadyHubMaxEntriesPerL1          int
	QueueReadyHubOverflowProbeInterval    uint64
	QueueReadyHubRotationDispatchInterval uint64
	QueueLeaderInterval                   time.Duration
	QueueMaintInterval                    time.Duration
	ClaimWorkLimit                        int

	// CatchupBandwidthBytesPerSec limits snapshot downloads across both pools.
	// a nonpositive value leaves downloads unlimited.
	CatchupBandwidthBytesPerSec int64
	// CatchupFlushBytesPerSec limits each run snapshot flush on the primary.
	// a nonpositive value leaves flushes unlimited.
	CatchupFlushBytesPerSec int64
	// MaxConcurrentCatchups limits concurrent catchups in each of two pools.
	// run shards use a separate pool so large snapshots cannot take all
	// the slots for idem, KV and queue shards.  zero selects the default.
	MaxConcurrentCatchups int
	// MountConcurrency bounds the number of newly assigned shards mounted in
	// parallel during ReconcileTable. Zero defaults to min(8, max(GOMAXPROCS, 2));
	// 1 disables parallel mounting; negative values are rejected.
	MountConcurrency        int
	AckTimeout              time.Duration
	TimeoutEvictAfter       time.Duration
	SlowFollowerThresholdUS uint64
	SlowFollowerDuration    time.Duration
	// Replication pipelining and bulk batching tuning. Zero values apply
	// production defaults (4 Control / 2 Bulk, memory-scaled byte budgets).
	ReplMaxInFlightBatches           int
	ReplMaxInFlightBulkBatches       int
	ReplMaxInFlightBytes             int
	ReplMaxBulkBatchBytes            int
	ReplBulkCoalesceRecordBytes      int
	ReplPipelineMinControlBatchBytes int
	ReplNodeByteBudgetBytes          int64

	// TopKSampleRate configures 1-in-N non-error sampling on per-shard rolling
	// Top-K trackers (errors are always recorded 1-in-1). Values <= 0 default
	// to 16; set to 1 to record every operation without sampling.
	TopKSampleRate int64

	// Logger receives structured operational logs for this node, its shared WAL,
	// and all mounted shard replicas/engines. Defaults to slog.Default().
	Logger *slog.Logger

	TraceSink func(TraceEvent)
}

var bootIDSeq atomic.Uint64

func (c NodeConfig) effectiveRunSizing() (maxRuns, initialRuns, numSprigs, arenaBytes int) {
	opts := make([]engine.Option, 0, len(c.EngineOpts)+4)
	opts = append(opts, c.EngineOpts...)
	if c.RunIndexBudgetBytes > 0 {
		opts = append(opts, engine.WithRunIndexBudget(engine.NewRunIndexBudget(c.RunIndexBudgetBytes)))
	}
	if c.RunMaxRuns != 0 {
		opts = append(opts, engine.WithMaxRuns(c.RunMaxRuns))
	}
	if c.RunIndexSprigs != 0 {
		opts = append(opts, engine.WithNumSprigs(c.RunIndexSprigs))
	}
	if c.RunArenaBytes != 0 {
		opts = append(opts, engine.WithArenaBytes(c.RunArenaBytes))
	}
	return engine.ResolveRunIndexSizing(opts...)
}

func (c NodeConfig) validateRunConfig() error {
	if c.RunMaxRuns < 0 {
		return fmt.Errorf("cluster: NodeConfig.RunMaxRuns must be >= 0 (got %d): %w", c.RunMaxRuns, statestore.ErrInvalidArg)
	}
	if c.RunIndexSprigs < 0 {
		return fmt.Errorf("cluster: NodeConfig.RunIndexSprigs must be >= 0 (got %d): %w", c.RunIndexSprigs, statestore.ErrInvalidArg)
	}
	if c.RunArenaBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.RunArenaBytes must be >= 0 (got %d): %w", c.RunArenaBytes, statestore.ErrInvalidArg)
	}
	if c.RunFlushAge < 0 {
		return fmt.Errorf("cluster: NodeConfig.RunFlushAge must be >= 0 (got %v): %w", c.RunFlushAge, statestore.ErrInvalidArg)
	}
	if math.IsNaN(c.RunHighWaterMark) || c.RunHighWaterMark < 0 || c.RunHighWaterMark > 1 {
		return fmt.Errorf("cluster: NodeConfig.RunHighWaterMark must be in [0, 1] (got %v): %w", c.RunHighWaterMark, statestore.ErrInvalidArg)
	}
	if c.RunIndexBudgetBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.RunIndexBudgetBytes must be >= 0 (got %d): %w", c.RunIndexBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.IdemPebbleCacheBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.IdemPebbleCacheBytes must be >= 0 (got %d): %w", c.IdemPebbleCacheBytes, statestore.ErrInvalidArg)
	}
	if c.IdemPebbleMemTableBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.IdemPebbleMemTableBytes must be >= 0 (got %d): %w", c.IdemPebbleMemTableBytes, statestore.ErrInvalidArg)
	}
	if c.IdemMinBlockCacheBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.IdemMinBlockCacheBytes must be >= 0 (got %d): %w", c.IdemMinBlockCacheBytes, statestore.ErrInvalidArg)
	}
	if c.ShardKinds.Accepts(ShardKindRun) {
		maxRuns, initialRuns, numSprigs, arenaBytes := c.effectiveRunSizing()
		if c.RunIndexBudgetBytes > 0 {
			if _, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); err != nil {
				return fmt.Errorf("cluster: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
			}
		} else {
			if initialRuns < 0 {
				return fmt.Errorf("cluster: invalid run index sizing: negative initialMaxRuns %d: %w", initialRuns, statestore.ErrInvalidArg)
			}
			if initialRuns > 0 {
				if _, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); err != nil {
					return fmt.Errorf("cluster: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
				}
			} else if _, err := engine.EstimateRunIndexBytes(maxRuns, numSprigs); err != nil {
				return fmt.Errorf("cluster: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
			}
		}
		if err := engine.ValidateArenaBytes(arenaBytes); err != nil {
			return fmt.Errorf("cluster: %w", err)
		}
		if c.RunIndexBudgetBytes > 0 {
			if err := ValidateRunIndexBudgetWithInitial(c.RunIndexBudgetBytes, maxRuns, initialRuns, numSprigs, 1); err != nil {
				return err
			}
		}
	} else {
		if c.RunMaxRuns > 0 || c.RunIndexSprigs > 0 {
			if _, err := engine.EstimateRunIndexBytes(c.RunMaxRuns, c.RunIndexSprigs); err != nil {
				return fmt.Errorf("cluster: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
			}
		}
		if c.RunArenaBytes > 0 {
			if err := engine.ValidateArenaBytes(c.RunArenaBytes); err != nil {
				return fmt.Errorf("cluster: %w", err)
			}
		}
	}
	return nil
}

func (c NodeConfig) validateBudgetAndAdmissionConfig() error {
	if c.PebbleMaxConcurrentCompactions < 0 {
		return fmt.Errorf("cluster: NodeConfig.PebbleMaxConcurrentCompactions must be >= 0 (got %d): %w", c.PebbleMaxConcurrentCompactions, statestore.ErrInvalidArg)
	}
	if c.PebbleTargetByteDeletionRate < 0 {
		return fmt.Errorf("cluster: NodeConfig.PebbleTargetByteDeletionRate must be >= 0 (got %d): %w", c.PebbleTargetByteDeletionRate, statestore.ErrInvalidArg)
	}
	if c.NodeMemoryTotalBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.NodeMemoryTotalBytes must be >= 0 (got %d): %w", c.NodeMemoryTotalBytes, statestore.ErrInvalidArg)
	}
	if c.NodeRunArenaBudgetBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.NodeRunArenaBudgetBytes must be >= 0 (got %d): %w", c.NodeRunArenaBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeQueueArenaBudgetBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.NodeQueueArenaBudgetBytes must be >= 0 (got %d): %w", c.NodeQueueArenaBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeQueueFinalizeBudgetBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.NodeQueueFinalizeBudgetBytes must be >= 0 (got %d): %w", c.NodeQueueFinalizeBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeTailBudgetBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.NodeTailBudgetBytes must be >= 0 (got %d): %w", c.NodeTailBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeStagingBudgetBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.NodeStagingBudgetBytes must be >= 0 (got %d): %w", c.NodeStagingBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.DiskRejectUsedPct < 0 || c.DiskRejectUsedPct == 1 || c.DiskRejectUsedPct >= 100 {
		return fmt.Errorf("cluster: NodeConfig.DiskRejectUsedPct must be 0 or in [2, 99] (got %d): %w", c.DiskRejectUsedPct, statestore.ErrInvalidArg)
	}
	if c.DiskRecoverUsedPct < 0 || c.DiskRecoverUsedPct >= 100 {
		return fmt.Errorf("cluster: NodeConfig.DiskRecoverUsedPct must be in [0, 99] (got %d): %w", c.DiskRecoverUsedPct, statestore.ErrInvalidArg)
	}
	effReject := c.DiskRejectUsedPct
	if effReject == 0 {
		effReject = DefaultDiskRejectUsedPct
	}
	if c.DiskRecoverUsedPct > 0 && c.DiskRecoverUsedPct >= effReject {
		return fmt.Errorf("cluster: NodeConfig.DiskRecoverUsedPct (%d) must be < DiskRejectUsedPct (%d): %w", c.DiskRecoverUsedPct, effReject, statestore.ErrInvalidArg)
	}
	if c.DiskProbeInterval < 0 {
		return fmt.Errorf("cluster: NodeConfig.DiskProbeInterval must be >= 0 (got %v): %w", c.DiskProbeInterval, statestore.ErrInvalidArg)
	}
	return nil
}

func (c NodeConfig) diskAdmissionEnabled() bool {
	return c.DiskRejectUsedPct > 0 || c.MinFreeDiskBytes > 0
}

func (c NodeConfig) effectiveDiskLimits() (minFreeBytes uint64, rejectUsedPct, recoverUsedPct int) {
	rejectUsedPct = c.DiskRejectUsedPct
	if rejectUsedPct == 0 {
		rejectUsedPct = DefaultDiskRejectUsedPct
	}
	recoverUsedPct = c.DiskRecoverUsedPct
	if recoverUsedPct == 0 {
		recoverUsedPct = min(DefaultDiskRecoverUsedPct, max(1, rejectUsedPct-5))
	}
	return c.MinFreeDiskBytes, rejectUsedPct, recoverUsedPct
}

func (c NodeConfig) withDefaults() NodeConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.BootID == "" && c.NodeID != "" {
		c.BootID = fmt.Sprintf("%s-boot-%d-%d", c.NodeID, c.Clock.NowMS(), bootIDSeq.Add(1))
	}
	if c.ReportInterval <= 0 {
		c.ReportInterval = defaultNodeReportInterval
	}
	if c.TopKSampleRate <= 0 {
		c.TopKSampleRate = defaultTopKSampleRate
	}
	if c.PebbleMaxConcurrentCompactions == 0 {
		c.PebbleMaxConcurrentCompactions = DefaultPebbleMaxConcurrentCompactions
	}
	if c.IdemPebbleCacheBytes == 0 {
		c.IdemPebbleCacheBytes = DefaultIdemPebbleCacheBytes
	}
	if c.IdemPebbleMemTableBytes == 0 {
		c.IdemPebbleMemTableBytes = DefaultIdemPebbleMemTableBytes
	}
	if c.IdemMinBlockCacheBytes == 0 {
		c.IdemMinBlockCacheBytes = DefaultMinIdemBlockCacheBytes
	}
	if c.WALMaxPendingBytes == 0 {
		c.WALMaxPendingBytes = DefaultWALMaxPendingBytes
	}
	if c.DiskProbeInterval == 0 {
		c.DiskProbeInterval = DefaultDiskProbeInterval
	}
	if c.MaxConcurrentCatchups == 0 {
		c.MaxConcurrentCatchups = DefaultMaxConcurrentCatchups
	}
	if c.MountConcurrency == 0 {
		c.MountConcurrency = defaultMountConcurrency()
	}
	if c.ReplMaxInFlightBatches == 0 {
		c.ReplMaxInFlightBatches = DefaultNodeReplMaxInFlightBatches
	}
	if c.ReplMaxInFlightBulkBatches == 0 {
		c.ReplMaxInFlightBulkBatches = DefaultNodeReplMaxInFlightBulkBatches
	}
	if c.ReplMaxBulkBatchBytes == 0 {
		c.ReplMaxBulkBatchBytes = DefaultReplMaxBulkBatchBytes
	}
	if c.ReplBulkCoalesceRecordBytes == 0 {
		c.ReplBulkCoalesceRecordBytes = DefaultNodeBulkCoalesceRecordBytes
	}
	if c.ReplPipelineMinControlBatchBytes == 0 {
		c.ReplPipelineMinControlBatchBytes = DefaultNodePipelineMinControlBatchBytes
	}
	if c.ReplNodeByteBudgetBytes == 0 {
		c.ReplNodeByteBudgetBytes = DefaultNodeReplByteBudgetBytes()
	}
	return c.withKVDefaults().withQueueDefaults()
}

// reclaimableStore is implemented by shard stores that advance their
// shared-WAL checkpoint during periodic node WAL reclamation (IdemStore, KVShard).
type reclaimableStore interface {
	ReclaimWAL() error
}

// contextReclaimableStore is implemented by shard stores whose WAL reclamation
// honors a context deadline so a stalled flush cannot block other shards.
type contextReclaimableStore interface {
	ReclaimWALContext(ctx context.Context) error
}

var (
	_ contextReclaimableStore  = (*KVShard)(nil)
	_ contextReclaimableStore  = (*KVGroup)(nil)
	_ contextReclaimableStore  = (*QueueGroup)(nil)
	_ contextReclaimableStore  = (*IdemStore)(nil)
	_ contextReclaimableStore  = (*engine.Engine)(nil)
	_ healthCheckStore         = (*engine.Engine)(nil)
	_ contextFlushPendingStore = (*engine.Engine)(nil)
)

// replayReclaimableStore is implemented by shard stores whose WAL reclamation
// accepts a byte replay retention budget (*engine.Engine).
type replayReclaimableStore interface {
	ReclaimWAL(keepReplayBytes int64) (int, error)
}

// stuckFencedEscalatableStore is a shard store that can mark a stuck fenced
// follower as needing catchup on disk before the node forgets its shared WAL
// floor.
type stuckFencedEscalatableStore interface {
	EscalateStuckFenced() (bool, error)
	NeedsCatchup() bool
}

var (
	_ stuckFencedEscalatableStore = (*engine.Engine)(nil)
	_ stuckFencedEscalatableStore = (*IdemStore)(nil)
	_ stuckFencedEscalatableStore = (*KVShard)(nil)
	_ stuckFencedEscalatableStore = (*KVGroup)(nil)
	_ stuckFencedEscalatableStore = (*QueueGroup)(nil)
)

type mountedShard struct {
	shardID             uint32
	kind                ShardKind
	eng                 *engine.Engine
	idem                *IdemStore
	idemPebble          bool
	kvGroup             *KVGroup
	kvPebble            bool
	kvBulkReadSem       chan struct{}
	queue               *QueueShard
	queueGroup          *QueueGroup
	queuePebble         bool
	queueRotateTrigger  func(nowMS, lookaheadMS int64)
	queueHasMatPending  func() bool
	checkPrimaryWriteFn func() error
	store               shardStore
	snap                FileSnapshotStore
	reclaimer           *DeferredReclaimer
	replica             *Replica
	catchupFS           sys.FileStore
	topk                *topk.Tracker

	// Guarded by Node.reconcileMu; tracks last observed primary ISR for metric deltas.
	lastInSyncInit bool
	lastInSync     []string

	catchupMu        sync.Mutex
	catchingUp       bool
	catchupDoneEpoch uint64
	catchupDoneTerm  uint64
	catchupCancel    context.CancelFunc
	catchupWG        sync.WaitGroup
	catchupAttempts  atomic.Uint64
	catchupWarn      *storemetrics.WarnLimiter
	maintWarn        *storemetrics.WarnLimiter

	// checkFollowerStall reads and writes the stall fields under catchupMu.
	// it resets them when the durable LSN moves, when the replica is not a
	// follower that the check applies to, and after the check fires.
	// stallDurable and stallSince are the durable LSN and the time of the last
	// reset.  stallCommitted is the primary commit point at the last reset, or
	// the first one above stallDurable after it.
	stallDurable   uint64
	stallCommitted uint64
	stallSince     time.Duration

	// the fence and WAL checkpoint state of a fenced follower.  catchupMu
	// protects it.  SendReport and ReconcileTable read stuckFenced with no
	// lock.
	fencedTracked          bool
	fencedRetry            bool
	fencedRetryLSN         uint64
	fenceTimerGen          uint64 // a new fence or replay progress changes it
	fenceGen               uint64 // only a new fence changes it
	fencedSinceMono        time.Duration
	fencedSafeLSN          uint64
	fencedAppliedLSN       uint64
	pinnedTracked          bool          // an assessment found the shard over the byte trigger
	pinnedSinceMono        time.Duration // replay progress does not reset it, so a slow InSync follower still reports Stuck
	stuckFenced            atomic.Bool
	unfenceReclaimNotified atomic.Bool
}

func (ms *mountedShard) mountedStore() shardStore {
	if ms.store != nil {
		return ms.store
	}
	if ms.replica != nil && ms.replica.store != nil {
		return ms.replica.store
	}
	if ms.eng != nil {
		return ms.eng
	}
	if ms.idem != nil {
		return ms.idem
	}
	if ms.kvGroup != nil {
		return ms.kvGroup
	}
	if ms.queue != nil {
		return ms.queue
	}
	if ms.queueGroup != nil {
		return ms.queueGroup
	}
	return nil
}

func (ms *mountedShard) snapshotStore() FileSnapshotStore {
	if ms.snap != nil {
		return ms.snap
	}
	if ms.replica != nil && ms.replica.snap != nil {
		return ms.replica.snap
	}
	if ms.eng != nil {
		return runEngineSnapshot{Engine: ms.eng}
	}
	if ms.idem != nil {
		return ms.idem.FileSnapshotStore()
	}
	if snap, ok := ms.mountedStore().(FileSnapshotStore); ok {
		return snap
	}
	return nil
}

func (ms *mountedShard) closeStore() error {
	if c, ok := ms.mountedStore().(io.Closer); ok {
		return c.Close()
	}
	return nil
}

type cachedShardLease struct {
	term     uint64
	reqStart time.Duration
	leaseTTL time.Duration
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// Node is a storage node server that manages a shared per-node WAL, mounts
// local run and idempotency shard replicas according to the routing Table,
// renews monotonic leases with the Coordinator, and serves replication, client,
// coordinator, and admin RPCs.
type Node struct {
	watches        atomic.Pointer[latencyWatches]
	cfg            NodeConfig
	clock          sys.Clock
	logger         *slog.Logger
	coord          Coordinator
	transport      RPCTransport
	walCoord       *wal.NodeWALCoordinator
	walCoords      []*wal.NodeWALCoordinator
	walLayout      *wal.StripeLayout
	catchupLimiter *wal.DrainLimiter
	runIndexBudget *engine.RunIndexBudget
	replByteBudget *ReplByteBudget
	registered     atomic.Bool

	runCatchupSem    chan struct{}
	nonRunCatchupSem chan struct{}
	preparingRestart atomic.Bool

	reconcileMu          sync.Mutex
	reconcileRunning     atomic.Bool
	tableRefreshRunning  atomic.Bool
	tableRefreshLastMono atomic.Int64

	mu               sync.RWMutex
	replicas         map[uint32]*mountedShard
	replicasSnap     atomic.Pointer[map[uint32]*mountedShard]
	nonRuntimeShards map[uint32]*mountedShard
	tablePtr         atomic.Pointer[Table]

	// each periodic pass needs its own marks.  otherwise a sweep can consume
	// the only notice that a shard needs a commit sync.
	dirtyTrackingEnabled     bool
	runtimeDirty             shard.DirtySet
	reclaimDirty             shard.DirtySet
	commitDirty              shard.DirtySet
	sweepDirty               shard.DirtySet
	queueLeaderDirty         shard.DirtySet
	queueMaintDirty          shard.DirtySet
	dirtyFanoutMu            sync.Mutex
	dirtyScratch             []uint32
	reclaimVisitedShards     atomic.Uint64
	persistVisitedShards     atomic.Uint64
	kvSweepVisitedShards     atomic.Uint64
	queueLeaderVisitedShards atomic.Uint64
	queueMaintVisitedShards  atomic.Uint64
	reconciledVer            uint64
	reconciledVersion        atomic.Uint64
	reconcileFailVer         uint64
	reconcileNextRetryMono   time.Duration
	reconcileBackoff         time.Duration
	queueReopens             map[uint32]*queueReopen
	reconcileWarn            *storemetrics.WarnLimiter
	reportWarn               *storemetrics.WarnLimiter
	registerWarn             *storemetrics.WarnLimiter
	walReclaimWarn           *storemetrics.WarnLimiter
	walReclaimErrors         atomic.Uint64
	runWALBudgetMu           sync.Mutex
	walUnpinnedShards        shard.DirtySet
	fastReclaimActive        atomic.Bool
	fastReclaimResetBackoff  atomic.Bool
	lastReportOKAt           atomic.Int64
	lastShardLeases          map[uint32]cachedShardLease
	lastLeaderNowMS          int64
	started                  bool
	closed                   bool
	nodeCtx                  context.Context
	nodeCancel               context.CancelFunc
	reportWakeCh             chan struct{}
	walReclaimWakeCh         chan struct{}
	walFastReclaimWakeCh     chan struct{}
	kvPersistWakeCh          chan struct{}
	// tombstoneLanes partitions async Delete -> IdemShard tombstone delivery by
	// target Idem shard so a multi-second failover on one Idem shard cannot
	// starve deliveries to healthy Idem shards.
	tombstoneMu             sync.Mutex
	tombstoneLanes          map[uint32]chan engine.DeletedTombstoneInfo
	tombstoneSlots          [defaultIdemTombstoneMaxLanes]atomic.Int64
	tombstoneQueued         atomic.Int64
	tombstonePending        atomic.Int64
	tombstoneDrainMu        sync.Mutex
	tombstoneDrainCh        chan struct{}
	tombstoneReemitWarn     *storemetrics.WarnLimiter
	tombstoneDroppedTotal   atomic.Uint64
	tombstoneExhaustedTotal atomic.Uint64
	lastTombstoneErr        atomic.Pointer[string]

	// idemReemitPending contains the Idem shards that got a new primary or term
	// since idemRecoveryReemitLoop last ran.  advanceTable adds to it and must
	// not take n.mu, because ReconcileTable calls it with n.mu locked.
	idemReemitMu      sync.Mutex
	idemReemitPending map[uint32]struct{}
	idemReemitWake    chan struct{}

	pebbleCompactions *pebblecompaction.Scheduler

	kvCacheMu     sync.Mutex
	kvSharedCache *pebble.Cache
	kvOwnedCache  bool
	kvPoolInitMu  sync.Mutex
	kvPool        *pebblepool.Pool
	kvMemPool     *pebblepool.MemPool
	kvMetrics     kvNodeMetricsState

	claimWorkActive         atomic.Int64
	claimWorkRejected       atomic.Uint64
	claimWorkNodeRR         atomic.Uint64
	queueWakeHub            *nodeQueueWakeHub
	queueRotateProbe        atomic.Pointer[queueRotateProbePool]
	readyHubBudget          *queueengine.ElasticReadyHubBudget
	queuePoolInitMu         lockrank.Mutex[lockrank.QueuePoolInit]
	queuePool               *pebblepool.Pool
	queueMemPool            *pebblepool.MemPool
	queueArenaBudget        *queuev2.ElasticArenaBudget
	queueReadBufPool        *coldlog.ReadBufferPool
	queueColdIOPool         *sys.IOPool
	queueColdFDCache        *coldlog.SharedFDCache
	queueSpillPoolBudget    *atomic.Int64
	queueSpillPoolMaxBytes  int64
	lastQueueScrubCheckMono atomic.Int64

	idemCacheMu sync.Mutex
	idemCache   *pebble.Cache

	adminDebugHandler         atomic.Pointer[Handler]
	metrics                   nodeMetrics
	lastPerShardRunArenaBytes atomic.Int64
	diskSpaceProbe            func(dir string) (freeBytes, totalBytes uint64)

	bgWG sync.WaitGroup
}

// NewNode opens the shared per-node WAL, wraps it in a NodeWALCoordinator, and
// mounts any shards already assigned to cfg.NodeID in Coordinator.Table().
func NewNode(cfg NodeConfig) (*Node, error) {
	if cfg.NodeID == "" {
		return nil, errors.New("cluster: NodeConfig.NodeID is required")
	}
	if cfg.RF != 0 && cfg.RF != 1 && cfg.RF != 2 && cfg.RF != 3 {
		return nil, fmt.Errorf("%w: NodeConfig.RF must be between 1 and 3, got %d", ErrInvalidCommand, cfg.RF)
	}
	if cfg.KeyTTL <= 0 || cfg.KeyTTL.Milliseconds() <= 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.KeyTTL must be > 0 (got %v): %w", cfg.KeyTTL, statestore.ErrInvalidArg)
	}
	if cfg.MaxConcurrentCatchups < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.MaxConcurrentCatchups must be >= 0 (got %d): %w", cfg.MaxConcurrentCatchups, statestore.ErrInvalidArg)
	}
	if cfg.MountConcurrency < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.MountConcurrency must be >= 0 (got %d): %w", cfg.MountConcurrency, statestore.ErrInvalidArg)
	}
	if cfg.ReplMaxInFlightBatches < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplMaxInFlightBatches must be >= 0 (got %d): %w", cfg.ReplMaxInFlightBatches, statestore.ErrInvalidArg)
	}
	if cfg.ReplMaxInFlightBulkBatches < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplMaxInFlightBulkBatches must be >= 0 (got %d): %w", cfg.ReplMaxInFlightBulkBatches, statestore.ErrInvalidArg)
	}
	if cfg.ReplMaxInFlightBytes < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplMaxInFlightBytes must be >= 0 (got %d): %w", cfg.ReplMaxInFlightBytes, statestore.ErrInvalidArg)
	}
	if cfg.ReplMaxBulkBatchBytes < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplMaxBulkBatchBytes must be >= 0 (got %d): %w", cfg.ReplMaxBulkBatchBytes, statestore.ErrInvalidArg)
	}
	if cfg.ReplBulkCoalesceRecordBytes < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplBulkCoalesceRecordBytes must be >= 0 (got %d): %w", cfg.ReplBulkCoalesceRecordBytes, statestore.ErrInvalidArg)
	}
	if cfg.ReplPipelineMinControlBatchBytes < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplPipelineMinControlBatchBytes must be >= 0 (got %d): %w", cfg.ReplPipelineMinControlBatchBytes, statestore.ErrInvalidArg)
	}
	if cfg.ReplNodeByteBudgetBytes < 0 {
		return nil, fmt.Errorf("cluster: NodeConfig.ReplNodeByteBudgetBytes must be >= 0 (got %d): %w", cfg.ReplNodeByteBudgetBytes, statestore.ErrInvalidArg)
	}
	if cfg.WALStripes < 0 || cfg.WALStripes > MaxWALStripes {
		return nil, fmt.Errorf("cluster: invalid WAL stripe count %d: %w", cfg.WALStripes, statestore.ErrInvalidArg)
	}

	pureInMemory := cfg.InMemory && cfg.WALFS == nil && cfg.WALDir == "" && cfg.DataDir == ""
	if pureInMemory && cfg.WALStripes > 1 {
		return nil, errors.New("cluster: WAL stripes require persistent storage")
	}
	if err := cfg.validateRunConfig(); err != nil {
		return nil, err
	}
	if err := cfg.validateBudgetAndAdmissionConfig(); err != nil {
		return nil, err
	}
	if err := cfg.validateKVConfig(); err != nil {
		return nil, err
	}
	if err := cfg.validateQueueConfig(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()

	if cfg.DataDir != "" {
		if _, err := EnsureDataDirFormat(cfg.DataDir); err != nil {
			return nil, err
		}
	}
	if cfg.WALDir != "" {
		if _, err := EnsureDataDirFormat(cfg.WALDir); err != nil {
			return nil, err
		}
	}

	var walCoord *wal.NodeWALCoordinator
	var coords []*wal.NodeWALCoordinator
	var layout *wal.StripeLayout
	if !pureInMemory {
		walFS := cfg.WALFS
		if walFS == nil {
			walDir := cfg.WALDir
			if walDir == "" && cfg.DataDir != "" {
				walDir = filepath.Join(cfg.DataDir, "wal")
			}
			if walDir == "" {
				return nil, errors.New("cluster: NodeConfig requires WALFS, WALDir, or DataDir")
			}
			var err error
			walFS, err = sys.NewOSFileStore(walDir)
			if err != nil {
				return nil, fmt.Errorf("cluster: open wal dir %q: %w", walDir, err)
			}
		}

		walOpts := []wal.Option{
			wal.WithPerShardLSN(true),
			wal.WithClock(cfg.Clock),
			wal.WithLogger(cfg.Logger),
			wal.WithLZ4(!cfg.DisableLZ4WAL),
		}
		if cfg.WALSegmentBytes > 0 {
			walOpts = append(walOpts, wal.WithSegmentBytes(cfg.WALSegmentBytes))
		}
		if cfg.WALDelay > 0 {
			walOpts = append(walOpts, wal.WithWALDelay(cfg.WALDelay))
		}
		var logs []*wal.WAL
		var err error
		logs, layout, err = wal.OpenStripes(walFS, max(1, cfg.WALStripes), walOpts...)
		if err != nil {
			return nil, fmt.Errorf("cluster: open node wal: %w", err)
		}
		for _, w := range logs {
			coords = append(coords, wal.NewNodeWALCoordinator(w, cfg.Clock))
		}
		wal.ShareNodeAdmission(coords)
		walCoord = coords[0]
		if cfg.WALMaxPendingBytes > 0 {
			walCoord.SetMaxWALPendingBytes(cfg.WALMaxPendingBytes)
		} else {
			walCoord.SetMaxWALPendingBytes(0)
		}
		if cfg.diskAdmissionEnabled() {
			minFree, rejectPct, recoverPct := cfg.effectiveDiskLimits()
			walCoord.SetDiskSpaceLimits(minFree, rejectPct, recoverPct)
			walCoord.RefreshDiskSpace()
		}
	}

	var catchupLimiter *wal.DrainLimiter
	if cfg.CatchupBandwidthBytesPerSec > 0 {
		catchupLimiter = wal.NewDrainLimiter(cfg.CatchupBandwidthBytesPerSec, cfg.Clock)
	}

	var runIndexBudget *engine.RunIndexBudget
	if cfg.RunIndexBudgetBytes > 0 {
		runIndexBudget = engine.NewRunIndexBudget(cfg.RunIndexBudgetBytes)
	}

	var readyHubBudget *queueengine.ElasticReadyHubBudget
	if cfg.QueueReadyHubMaxEntries > 0 {
		readyHubBudget = queueengine.NewElasticReadyHubBudget(queueengine.ElasticReadyHubBudgetConfig{
			TotalEntries:    cfg.QueueReadyHubMaxEntries,
			MaxEntriesPerL1: cfg.QueueReadyHubMaxEntriesPerL1,
		})
	}

	replByteBudget := NewReplByteBudget(cfg.ReplNodeByteBudgetBytes, DefaultNodeReplOversizedSlots())

	nodeCtx, nodeCancel := context.WithCancel(context.Background())
	n := &Node{
		pebbleCompactions:    pebblecompaction.New(cfg.PebbleMaxConcurrentCompactions, cfg.PebbleTargetByteDeletionRate),
		cfg:                  cfg,
		clock:                cfg.Clock,
		logger:               cfg.Logger,
		coord:                cfg.Coordinator,
		transport:            cfg.Transport,
		walCoord:             walCoord,
		walCoords:            coords,
		walLayout:            layout,
		catchupLimiter:       catchupLimiter,
		runCatchupSem:        make(chan struct{}, cfg.MaxConcurrentCatchups),
		nonRunCatchupSem:     make(chan struct{}, cfg.MaxConcurrentCatchups),
		runIndexBudget:       runIndexBudget,
		replByteBudget:       replByteBudget,
		replicas:             make(map[uint32]*mountedShard),
		queueReopens:         make(map[uint32]*queueReopen),
		nonRuntimeShards:     make(map[uint32]*mountedShard),
		dirtyTrackingEnabled: true,
		lastShardLeases:      make(map[uint32]cachedShardLease),
		reconcileWarn:        storemetrics.NewWarnLimiter(0),
		reportWarn:           storemetrics.NewWarnLimiter(0),
		registerWarn:         storemetrics.NewWarnLimiter(0),
		walReclaimWarn:       storemetrics.NewWarnLimiter(0),
		tombstoneReemitWarn:  storemetrics.NewWarnLimiter(0),
		nodeCtx:              nodeCtx,
		nodeCancel:           nodeCancel,
		reportWakeCh:         make(chan struct{}, 1),
		walReclaimWakeCh:     make(chan struct{}, 1),
		walFastReclaimWakeCh: make(chan struct{}, 1),
		kvPersistWakeCh:      make(chan struct{}, 1),
		idemReemitWake:       make(chan struct{}, 1),
		queueWakeHub:         newNodeQueueWakeHub(cfg.Clock),
		readyHubBudget:       readyHubBudget,
	}
	n.publishReplicasSnapshotLocked()
	n.lastQueueScrubCheckMono.Store(int64(cfg.Clock.MonoNow()))

	if shouldEnableAsyncQueueRotateProbe(cfg.Clock) {
		n.queueRotateProbe.Store(newQueueRotateProbePool(nodeCtx, queueRotateProbeConcurrency, n.startBGGoroutine, n.runQueueRotateProbe))
	}
	n.startBGGoroutine(n.idemRecoveryReemitLoop)

	if n.coord != nil {
		if tbl := n.coord.Table(); tbl != nil && tbl.Version > 0 {
			// Defer background catchup until Start / ReconcileTable so callers
			// can register n.HandleRPC on the transport after NewNode returns
			// before outbound MsgCatchupStartReq triggers inbound live batches.
			if err := n.reconcileTable(nodeCtx, tbl, false); err != nil {
				_ = n.Close()
				return nil, err
			}
		}
	}

	return n, nil
}

// ID returns this node's unique identifier.
func (n *Node) ID() string { return n.cfg.NodeID }

// Addr returns this node's advertised RPC address.
func (n *Node) Addr() string { return n.cfg.Addr }

// Transport returns the node's configured RPC transport.
func (n *Node) Transport() RPCTransport { return n.transport }

// SetAdminDebugHandler connects the node to the admin RPC server.
func (n *Node) SetAdminDebugHandler(fn Handler) {
	if fn == nil {
		n.adminDebugHandler.Store(nil)
		return
	}
	n.adminDebugHandler.Store(&fn)
}

func (n *Node) log() *slog.Logger {
	return defaultLogger(n.logger)
}

// WALCoordinator returns the first stripe.  use WALCoordinatorForShard for shard operations.
func (n *Node) WALCoordinator() *wal.NodeWALCoordinator { return n.walCoord }

func (n *Node) shardWAL(id uint32) *wal.WAL {
	if c := n.WALCoordinatorForShard(id); c != nil {
		return c.WAL()
	}
	return nil
}

// RunIndexBudget returns the node-wide shared RunIndexBudget, or nil when no
// RunIndex byte budget is configured.
func (n *Node) RunIndexBudget() *engine.RunIndexBudget {
	if n == nil {
		return nil
	}
	return n.runIndexBudget
}

// ReadyHubBudget returns the node-wide elastic ReadyHub entry budget, or nil
// when QueueReadyHubMaxEntries is unbounded (0).
func (n *Node) ReadyHubBudget() *queueengine.ElasticReadyHubBudget {
	if n == nil {
		return nil
	}
	return n.readyHubBudget
}

func (n *Node) getOrCreateIdemCache() *pebble.Cache {
	n.idemCacheMu.Lock()
	defer n.idemCacheMu.Unlock()
	if n.idemCache != nil {
		return n.idemCache
	}
	cacheBytes := n.cfg.IdemPebbleCacheBytes
	if cacheBytes <= 0 {
		cacheBytes = DefaultIdemPebbleCacheBytes
	}
	n.idemCache = pebble.NewCache(cacheBytes)
	return n.idemCache
}

// closeIdemCache releases the node-owned shared Pebble block cache after all
// mounted IdemStore shards have closed their Pebble databases.
func (n *Node) closeIdemCache() {
	n.idemCacheMu.Lock()
	if n.idemCache != nil {
		n.idemCache.Unref()
		n.idemCache = nil
	}
	n.idemCacheMu.Unlock()
}

// publishReplicasSnapshotLocked publishes an immutable copy of n.replicas for
// lock-free hot-path RPC lookups. Caller must hold n.mu.Lock() (or be in NewNode
// before n is shared).
func (n *Node) publishReplicasSnapshotLocked() {
	snap := make(map[uint32]*mountedShard, len(n.replicas))
	for id, ms := range n.replicas {
		snap[id] = ms
	}
	n.replicasSnap.Store(&snap)
}

func (n *Node) mountedShardFast(shardID uint32) *mountedShard {
	if p := n.replicasSnap.Load(); p != nil {
		return (*p)[shardID]
	}
	return nil
}

// Replica returns the mounted *Replica for shardID, or nil if not hosted here.
func (n *Node) Replica(shardID uint32) *Replica {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.replica
}

// Engine returns the mounted *engine.Engine for a run shard, or nil if not
// hosted here or if shardID is an idempotency shard.
func (n *Node) Engine(shardID uint32) *engine.Engine {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.eng
}

// IdemStore returns the mounted *IdemStore for an idempotency shard, or nil if
// not hosted here or if shardID is a run shard.
func (n *Node) IdemStore(shardID uint32) *IdemStore {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.idem
}

// startBGGoroutine registers and launches a tracked background goroutine while
// owning n.mu so Close cannot race n.bgWG.Wait with concurrent n.bgWG.Add calls.
func (n *Node) startBGGoroutine(fn func()) bool {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return false
	}
	n.bgWG.Add(1)
	n.mu.Unlock()
	go func() {
		defer n.bgWG.Done()
		fn()
	}()
	return true
}

// Start registers the node (when connected to a leader coordinator), performs
// an initial table reconciliation and heartbeat report, and starts background
// table-watch and periodic report loops driven by the injected sys.Clock.
func (n *Node) Start(ctx context.Context) error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return ErrReplicaClosed
	}
	if n.started {
		n.mu.Unlock()
		return nil
	}
	n.started = true
	n.mu.Unlock()

	if n.coord != nil {
		if refresher, ok := n.coord.(interface {
			RefreshTable(context.Context) (*Table, error)
		}); ok {
			_, _ = refresher.RefreshTable(ctx)
		}
		n.maybeRegisterNode(ctx)
		var reconciledVersion uint64
		if tbl := n.currentTable(); tbl != nil && tbl.Version > 0 {
			if err := n.ReconcileTable(ctx, tbl); err != nil {
				n.mu.Lock()
				n.started = false
				n.mu.Unlock()
				return err
			}
			reconciledVersion = tbl.Version
		}
		if reply, err := n.SendReport(ctx); err == nil && reply.Table != nil && reply.Table.Version > reconciledVersion {
			if err := n.ReconcileTable(ctx, reply.Table); err == nil {
				reconciledVersion = reply.Table.Version
			}
		}

		if !n.startBGGoroutine(func() { n.watchLoop(n.nodeCtx, reconciledVersion) }) {
			return ErrReplicaClosed
		}
		if !n.startBGGoroutine(func() { n.reportLoop(n.nodeCtx) }) {
			return ErrReplicaClosed
		}
		if !n.startBGGoroutine(func() { n.walReclaimLoop(n.nodeCtx) }) {
			return ErrReplicaClosed
		}
	}
	if !n.startBGGoroutine(func() { n.kvCommitPersistLoop(n.nodeCtx) }) {
		return ErrReplicaClosed
	}
	if !n.startBGGoroutine(func() { n.kvSweepLoop(n.nodeCtx) }) {
		return ErrReplicaClosed
	}
	if !n.startBGGoroutine(func() { n.queueLeaderLoop(n.nodeCtx) }) {
		return ErrReplicaClosed
	}
	if !n.startBGGoroutine(func() { n.queueMaintLoop(n.nodeCtx) }) {
		return ErrReplicaClosed
	}
	if n.walCoord != nil && n.cfg.diskAdmissionEnabled() {
		n.refreshDiskSpace()
		if !n.startBGGoroutine(func() { n.diskProbeLoop(n.nodeCtx) }) {
			return ErrReplicaClosed
		}
	}
	return nil
}

// WALHalted reports a failure on any stripe.  shard admission checks only its own WAL.
func (n *Node) WALHalted() bool {
	if n != nil {
		for _, c := range n.walCoordinators() {
			if w := c.WAL(); w != nil && w.Halted() {
				return true
			}
		}
	}
	return false
}

// DiskFull reports whether the node's disk-full admission latch is tripped on
// either the WAL or data volume. Lock-free.
func (n *Node) DiskFull() bool {
	return n != nil && n.walCoord != nil && n.walCoord.DiskFull()
}

func (n *Node) probeDiskSpaceForPath(dir string) (freeBytes, totalBytes uint64) {
	if n != nil && n.diskSpaceProbe != nil {
		return n.diskSpaceProbe(dir)
	}
	return diskSpaceForPath(dir)
}

// walDiskSpaceFallback probes the WAL directory's filesystem when the WAL
// coordinator has no cached disk-space snapshot yet. When WALDir is unset and
// DataDir is set, it probes filepath.Join(DataDir, "wal") first because that
// subdirectory may be a dedicated mount, falling back to DataDir only if that
// probe returns total == 0.
func (n *Node) walDiskSpaceFallback() (freeBytes, totalBytes uint64) {
	if n == nil || n.cfg.WALFS != nil {
		return 0, 0
	}
	if n.cfg.WALDir != "" {
		return n.probeDiskSpaceForPath(n.cfg.WALDir)
	}
	if n.cfg.DataDir != "" {
		if free, total := n.probeDiskSpaceForPath(filepath.Join(n.cfg.DataDir, "wal")); total > 0 {
			return free, total
		}
		return n.probeDiskSpaceForPath(n.cfg.DataDir)
	}
	return 0, 0
}

// refreshDiskSpace probes the shared WAL filesystem and always updates the data
// volume when DataDir is configured so NodeWALCoordinator tracks both volumes
// independently (including when <DataDir>/wal is a separate mount with WALDir unset).
func (n *Node) refreshDiskSpace() {
	if n.walCoord == nil {
		return
	}
	n.walCoord.RefreshDiskSpace()
	if n.cfg.DataDirDiskSpaceFn != nil {
		if free, total, ok := n.cfg.DataDirDiskSpaceFn(); ok && total > 0 {
			n.walCoord.UpdateDataDiskSpace(free, total)
		}
	} else if n.cfg.DataDir != "" {
		if free, total := n.probeDiskSpaceForPath(n.cfg.DataDir); total > 0 {
			n.walCoord.UpdateDataDiskSpace(free, total)
		}
	}
	n.syncRunWALBudgets()
	if n.reconciledVersion.Load() > 0 && !n.fastReclaimActive.Load() && n.walAboveFastReclaimThreshold() {
		n.wakeFastWALReclaim()
	}
}

// diskProbeLoop periodically refreshes NodeWALCoordinator's lock-free
// disk-space snapshot off the write path using the injected sys.Clock.
func (n *Node) diskProbeLoop(ctx context.Context) {
	if n.walCoord == nil {
		return
	}
	interval := n.cfg.DiskProbeInterval
	if interval <= 0 {
		interval = DefaultDiskProbeInterval
	}
	tickCh := make(chan struct{}, 1)
	var timerMu sync.Mutex
	stopped := false
	var timer sys.Timer

	scheduleNext := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		timer = n.clock.AfterFunc(interval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
	}
	scheduleNext()
	defer func() {
		timerMu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			n.refreshDiskSpace()
			n.reopenFullDiskQueueGroups()
			scheduleNext()
		}
	}
}

// BootID returns this node incarnation's unique boot identifier.
func (n *Node) BootID() string {
	if n == nil {
		return ""
	}
	return n.cfg.BootID
}

// ProposeForward proposes cmd to the local coordinator leader, or forwards it
// over RPC to the current coordinator leader when this node is not leader.
func (n *Node) ProposeForward(ctx context.Context, cmd Command) (*Table, error) {
	return n.proposeForward(ctx, cmd)
}

func (n *Node) proposeForward(ctx context.Context, cmd Command) (*Table, error) {
	if n.coord == nil {
		return nil, ErrNotLeader
	}
	if err := n.checkExpandAntiFlapGate(cmd); err != nil {
		return nil, err
	}
	tbl, err := n.coord.Propose(ctx, cmd)
	if err != nil && errors.Is(err, ErrNotLeader) {
		leaderAddr := n.coord.LeaderAddr()
		if leaderAddr != "" && leaderAddr != n.cfg.Addr && n.transport != nil {
			reqBytes, encErr := EncodeProposeReq(cmd)
			if encErr != nil {
				return nil, encErr
			}
			// a promotion proposes here while reconcileMu is locked.  a Raft
			// leader that does not answer must not stop every table change on
			// this node until the TCP read timeout.
			callCtx, cancelCall := withClockTimeout(ctx, n.clock, n.currentTable().LeaseTTL()/3)
			respID, respBytes, rpcErr := n.transport.CallBulk(callCtx, leaderAddr, MsgProposeReq, reqBytes)
			cancelCall()
			if rpcErr != nil {
				return nil, rpcErr
			}
			if respID != MsgProposeResp {
				return nil, fmt.Errorf("%w: unexpected propose response id %d", ErrInvalidMessage, respID)
			}
			tbl, err = DecodeProposeResp(respBytes)
		}
	}
	if err == nil && tbl != nil {
		n.advanceTable(tbl, false)
	}
	return tbl, err
}

func (n *Node) forwardLeaderTimeoutShrink(
	ctx context.Context,
	shardID uint32,
	followerID, proposerNodeID, proposerBootID string,
	expectedTerm, expectedEpoch uint64,
) error {
	if n.coord == nil {
		return ErrNotLeader
	}
	if n.cfg.Controller != nil && n.coord.IsLeader() {
		return n.cfg.Controller.ProposeTimeoutShrink(ctx, shardID, followerID, proposerNodeID, proposerBootID, expectedTerm, expectedEpoch)
	}
	var candidates []string
	seen := make(map[string]bool)
	add := func(addr string) {
		if addr != "" && addr != n.cfg.Addr && !seen[addr] {
			seen[addr] = true
			candidates = append(candidates, addr)
		}
	}
	add(n.coord.LeaderAddr())
	if rc, ok := n.coord.(*RemoteCoordinator); ok {
		for _, addr := range rc.candidateAddrsCtx(ctx, false) {
			add(addr)
		}
	}
	if len(candidates) == 0 || n.transport == nil {
		// Standalone test fallback when using an in-memory coordinator without a
		// wired Controller or remote leader address.
		if n.coord.IsLeader() && n.cfg.Controller == nil {
			_, err := n.coord.Propose(ctx, Command{
				Type:           CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  expectedEpoch,
				ExpectedTerm:   expectedTerm,
				ProposerNodeID: proposerNodeID,
				ProposerBootID: proposerBootID,
				NodeID:         followerID,
			})
			return err
		}
		return ErrNotLeader
	}
	reqBytes := EncodeLeaderTimeoutShrinkReq(LeaderTimeoutShrinkReqMsg{
		ShardID:        shardID,
		FollowerID:     followerID,
		ProposerNodeID: proposerNodeID,
		ProposerBootID: proposerBootID,
		ExpectedTerm:   expectedTerm,
		ExpectedEpoch:  expectedEpoch,
	})
	var lastErr error
	for i := 0; i < len(candidates); i++ {
		addr := candidates[i]
		respID, respBytes, err := n.transport.Call(ctx, addr, MsgLeaderTimeoutShrinkReq, reqBytes)
		if err != nil {
			lastErr = err
			continue
		}
		if respID != MsgLeaderTimeoutShrinkResp {
			lastErr = fmt.Errorf("%w: unexpected leader timeout shrink response id %d", ErrInvalidMessage, respID)
			continue
		}
		resp, err := DecodeLeaderTimeoutShrinkResp(respBytes)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.OK {
			return nil
		}
		wErr := DecodeWireError(resp.Err)
		var nle *NotLeaderError
		if errors.As(wErr, &nle) {
			lastErr = wErr
			if nle.LeaderAddr != "" && nle.LeaderAddr != n.cfg.Addr && !seen[nle.LeaderAddr] {
				seen[nle.LeaderAddr] = true
				candidates = append(candidates, nle.LeaderAddr)
			}
			continue
		}
		if wErr != nil {
			return wErr
		}
		return errors.New("cluster: leader timeout shrink failed")
	}
	if lastErr != nil {
		return lastErr
	}
	return ErrNotLeader
}

func (n *Node) clockTimes() (time.Duration, time.Time) {
	if n.clock != nil {
		return n.clock.MonoNow(), n.clock.Now()
	}
	now := time.Now()
	return time.Duration(now.UnixNano()), now
}

func (n *Node) minPrimaryLeaseRemainingMS() int64 {
	if n == nil {
		return 0
	}
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return 0
	}
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		replicas = append(replicas, ms)
	}
	n.mu.RUnlock()

	nowMono, _ := n.clockTimes()
	var (
		hasOpenPrimary bool
		minRemMS       int64
	)
	for _, ms := range replicas {
		if ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() {
			continue
		}
		var remMS int64
		if l := ms.replica.Lease(); l != nil {
			rem := l.Remaining(nowMono)
			if rem > 0 {
				remMS = rem.Milliseconds()
			}
		}
		if !hasOpenPrimary || remMS < minRemMS {
			minRemMS = remMS
			hasOpenPrimary = true
		}
	}
	if !hasOpenPrimary {
		return 0
	}
	return minRemMS
}

func jitteredCatchupRetryBackoff(clk sys.Clock, backoff time.Duration) time.Duration {
	if backoff <= 1 {
		return backoff
	}
	if _, isReal := clk.(*sys.RealClock); !isReal {
		return backoff
	}
	half := backoff / 2
	if half <= 0 {
		return backoff
	}
	return half + time.Duration(rand.Int64N(int64(half)))
}

func classifyLeaseRenewalError(err, forwardRPCErr error, noLeader bool) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(forwardRPCErr, context.DeadlineExceeded) {
		return "timeout"
	}
	if noLeader {
		return "no_leader"
	}
	if forwardRPCErr != nil {
		return "rpc_err"
	}
	if errors.Is(err, ErrNotLeader) {
		var nle *NotLeaderError
		if errors.As(err, &nle) && nle.LeaderAddr == "" {
			return "no_leader"
		}
		return "not_leader"
	}
	if errors.Is(err, context.Canceled) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "rpc_err"
	}
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "dial") || strings.Contains(msg, "connection") || strings.Contains(msg, "transport") || strings.Contains(msg, "rpc") {
			return "rpc_err"
		}
	}
	return "other"
}

func classifyTombstoneFailReason(noPrimary bool, rpcErr error, respErrMsg string, permanent bool) string {
	if noPrimary {
		return "no_primary"
	}
	if permanent {
		return "permanent"
	}
	if rpcErr != nil {
		return "rpc_err"
	}
	if shouldRefreshTableForTombstoneErr(nil, respErrMsg) {
		return "not_primary"
	}
	return "rpc_err"
}

func (n *Node) setLastTombstoneErr(msg string) {
	if msg == "" {
		return
	}
	s := msg
	n.lastTombstoneErr.Store(&s)
}

func (n *Node) maybeRegisterNode(ctx context.Context) bool {
	if n.coord == nil {
		return false
	}
	tbl := n.coord.Table()
	if tbl == nil || tbl.Version == 0 {
		if refresher, ok := n.coord.(interface {
			RefreshTable(context.Context) (*Table, error)
		}); ok {
			refreshed, err := refresher.RefreshTable(ctx)
			if err != nil {
				metrics.IncrStatestoreNodeRegisterAttemptsCounter(ctx, 1, metrics.CounterOpt{
					PkgName: storemetrics.PkgName,
					Tags:    map[string]any{"result": "err"},
				})
				if ctx.Err() == nil && !n.isClosed() && n.registerWarn != nil {
					mono, wall := n.clockTimes()
					if shouldLog, consecutive, suppressed := n.registerWarn.Fail(mono, wall, err); shouldLog {
						n.log().Warn("cluster: node registration table refresh failed",
							"node_id", n.cfg.NodeID,
							"consecutive_errs", consecutive,
							"suppressed", suppressed,
							"err", err,
						)
					}
				}
				return false
			}
			tbl = refreshed
		}
	}
	if tbl != nil {
		if existing, ok := tbl.Node(n.cfg.NodeID); ok {
			if existing.Removed {
				// Never resurrect a node that was explicitly removed via CmdRemoveNode.
				n.registered.Store(true)
				return true
			}
			if existing.Addr == n.cfg.Addr &&
				existing.BootID == n.cfg.BootID &&
				existing.AZ == n.cfg.AZ &&
				existing.ShardKinds == n.cfg.ShardKinds &&
				(!n.cfg.Voter || existing.Voter) &&
				(existing.FormatVersion == CurrentFormatVersion || (existing.FormatVersion == 0 && tbl.MinFormatVersion == 0)) {
				n.registered.Store(true)
				return true
			}
		}
	}
	cmd := Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:            n.cfg.NodeID,
			Addr:          n.cfg.Addr,
			AZ:            n.cfg.AZ,
			BootID:        n.cfg.BootID,
			Voter:         n.cfg.Voter,
			ShardKinds:    n.cfg.ShardKinds,
			FormatVersion: CurrentFormatVersion,
		},
	}
	if _, err := n.proposeForward(ctx, cmd); err != nil {
		metrics.IncrStatestoreNodeRegisterAttemptsCounter(ctx, 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"result": "err"},
		})
		if ctx.Err() == nil && !n.isClosed() && n.registerWarn != nil {
			mono, wall := n.clockTimes()
			if shouldLog, consecutive, suppressed := n.registerWarn.Fail(mono, wall, err); shouldLog {
				n.log().Warn("cluster: node registration failed",
					"node_id", n.cfg.NodeID,
					"consecutive_errs", consecutive,
					"suppressed", suppressed,
					"err", err,
				)
			}
		}
		return false
	}
	metrics.IncrStatestoreNodeRegisterAttemptsCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags:    map[string]any{"result": "ok"},
	})
	if n.registerWarn != nil {
		if recovered, prevConsec, suppressed := n.registerWarn.Succeed(); recovered {
			n.log().Info("cluster: node registration recovered",
				"node_id", n.cfg.NodeID,
				"prev_consecutive_errs", prevConsec,
				"suppressed", suppressed,
			)
		}
	}
	n.registered.Store(true)
	return true
}

func (n *Node) triggerAsyncReconcile(tbl *Table) {
	if tbl == nil {
		return
	}
	if !n.reconcileRunning.CompareAndSwap(false, true) {
		return
	}
	started := n.startBGGoroutine(func() {
		defer n.reconcileRunning.Store(false)
		cur := tbl
		for {
			if err := n.ReconcileTable(n.nodeCtx, cur); err != nil {
				return
			}
			n.mu.RLock()
			var next *Table
			if curTbl := n.tablePtr.Load(); !n.closed && curTbl != nil && curTbl.Version > n.reconciledVer {
				next = curTbl
			}
			n.mu.RUnlock()
			if next == nil || next.Version <= cur.Version {
				return
			}
			cur = next
		}
	})
	if !started {
		n.reconcileRunning.Store(false)
	}
}

func (n *Node) maybeRetryReconcile() {
	nowMono := n.clock.MonoNow()
	n.mu.RLock()
	tbl := n.tablePtr.Load()
	if n.closed || tbl == nil {
		n.mu.RUnlock()
		return
	}
	if n.reconcileFailVer == tbl.Version && nowMono < n.reconcileNextRetryMono {
		n.mu.RUnlock()
		return
	}
	if tbl.Version > n.reconciledVer {
		n.mu.RUnlock()
		n.triggerAsyncReconcile(tbl)
		return
	}
	type retryCandidate struct {
		rep   *Replica
		shard ShardRow
	}
	var candidates []retryCandidate
	for sid, ms := range n.replicas {
		sr, ok := tbl.Shard(sid)
		if !ok || sr.Primary != n.cfg.NodeID {
			continue
		}
		if sr.PrimaryBootID != "" && n.cfg.BootID != "" && sr.PrimaryBootID != n.cfg.BootID {
			continue
		}
		candidates = append(candidates, retryCandidate{rep: ms.replica, shard: sr})
	}
	n.mu.RUnlock()
	for _, c := range candidates {
		if c.rep.NeedsPromotionRetry(c.shard) {
			n.triggerAsyncReconcile(tbl)
			return
		}
	}
}

func (n *Node) watchLoop(ctx context.Context, initialSeenVersion uint64) {
	seenVersion := initialSeenVersion
	for {
		tbl, err := n.coord.Watch(ctx, seenVersion)
		if err != nil {
			if ctx.Err() == nil && !n.isClosed() {
				n.log().Warn("cluster: routing table watch loop exited with error",
					"node_id", n.cfg.NodeID,
					"seen_version", seenVersion,
					"err", err,
				)
			}
			return
		}
		if tbl == nil {
			continue
		}
		if tbl.Version > seenVersion {
			seenVersion = tbl.Version
		}
		_ = n.ReconcileTable(ctx, tbl)
	}
}

func (n *Node) reportLoop(ctx context.Context) {
	tickCh := make(chan struct{}, 1)
	var timerMu sync.Mutex
	stopped := false
	var timer sys.Timer

	scheduleNext := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		timer = n.clock.AfterFunc(n.cfg.ReportInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
	}
	scheduleNext()
	defer func() {
		timerMu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-n.reportWakeCh:
			_, _ = n.SendReport(ctx)
			n.maybeRetryReconcile()
		case <-tickCh:
			_, _ = n.SendReport(ctx)
			n.maybeRetryReconcile()
			scheduleNext()
		}
	}
}

// walReclaimLoop periodically persists shard checkpoints/idem snapshots and
// reclaims obsolete shared WAL segments on a dedicated goroutine so disk I/O
// never stalls lease renewals in reportLoop.
func (n *Node) walReclaimLoop(ctx context.Context) {
	// run one reclaim pass at startup after the first ReconcileTable mounted
	// the shards and registered their WAL floors.  without it, a node that
	// restarts within 30s keeps sealed WAL segments that nothing needs.
	if ctx.Err() == nil && n.reconciledVersion.Load() > 0 {
		// Drain any startup wake queued by initial ReconcileTable/SendReport
		// before running the startup pass so we do not immediately execute two
		// back-to-back ReclaimSharedWAL passes on boot.
		select {
		case <-n.walReclaimWakeCh:
		default:
		}
		_, _ = n.ReclaimSharedWAL()
	}

	tickCh := make(chan struct{}, 1)
	fastTickCh := make(chan struct{}, 1)
	var timerMu sync.Mutex
	stopped := false
	var timer sys.Timer
	var fastTimer sys.Timer
	fastBackoff := defaultFastWALReclaimInterval

	scheduleFull := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		if timer != nil {
			timer.Stop()
		}
		select {
		case <-tickCh:
		default:
		}
		timer = n.clock.AfterFunc(defaultWALReclaimInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
	}
	scheduleFast := func(reclaimed int) {
		if reclaimed > 0 || n.fastReclaimResetBackoff.Swap(false) {
			fastBackoff = defaultFastWALReclaimInterval
		} else {
			fastBackoff = min(fastBackoff*2, defaultWALReclaimInterval)
		}
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		if fastTimer != nil {
			fastTimer.Stop()
			fastTimer = nil
		}
		select {
		case <-fastTickCh:
		default:
		}
		if n.reconciledVersion.Load() == 0 || !n.walAboveFastReclaimThreshold() {
			n.fastReclaimActive.Store(false)
			fastBackoff = defaultFastWALReclaimInterval
			return
		}
		n.fastReclaimActive.Store(true)
		fastTimer = n.clock.AfterFunc(fastBackoff, func() {
			select {
			case fastTickCh <- struct{}{}:
			default:
			}
		})
	}
	scheduleFull()
	if n.reconciledVersion.Load() > 0 && n.walAboveFastReclaimThreshold() {
		scheduleFast(1)
	}
	defer func() {
		timerMu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		if fastTimer != nil {
			fastTimer.Stop()
		}
		n.fastReclaimActive.Store(false)
		timerMu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-n.walReclaimWakeCh:
			if n.reconciledVersion.Load() > 0 {
				reclaimed, _ := n.ReclaimSharedWAL()
				scheduleFast(reclaimed)
			}
		case <-n.walFastReclaimWakeCh:
			if n.reconciledVersion.Load() > 0 {
				reclaimed, _ := n.reclaimSharedWALFast()
				scheduleFast(reclaimed)
			}
		case <-fastTickCh:
			if n.reconciledVersion.Load() > 0 {
				reclaimed, _ := n.reclaimSharedWALFast()
				scheduleFast(reclaimed)
			} else {
				scheduleFast(0)
			}
		case <-tickCh:
			n.syncRunWALBudgets()
			reclaimed, _ := n.ReclaimSharedWAL()
			scheduleFull()
			scheduleFast(reclaimed)
		}
	}
}

func (n *Node) wakeWALReclaim() {
	select {
	case n.walReclaimWakeCh <- struct{}{}:
	default:
	}
}

func (n *Node) wakeFastWALReclaim() {
	select {
	case n.walFastReclaimWakeCh <- struct{}{}:
	default:
	}
}

func (n *Node) onCatchupUnpin(shardID uint32) {
	if n.walCoord == nil {
		return
	}
	n.walUnpinnedShards.MarkDirty(shardID)
	n.fastReclaimResetBackoff.Store(true)
	n.wakeFastWALReclaim()
}

func (n *Node) onRunCheckpointAdvance() {
	if n.reconciledVersion.Load() == 0 {
		return
	}
	n.fastReclaimResetBackoff.Store(true)
	if n.walAboveFastReclaimThreshold() {
		n.wakeFastWALReclaim()
	}
}

func satMulInt64(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func satAddInt64(a, b int64) int64 {
	if a < 0 {
		a = 0
	}
	if b < 0 {
		b = 0
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// walVolumeSpace returns the WAL volume's free/total bytes without altering
// disk-full admission state. Uses NodeWALCoordinator's cached disk probe when
// populated, falling back to a direct read-only WAL.DiskSpace() probe so
// automatic WAL soft-watermark sizing works even when disk admission is off.
func (n *Node) walVolumeSpace() (freeBytes, totalBytes uint64, known bool) {
	if n.walCoord == nil {
		return 0, 0, false
	}
	walVol, _ := n.walCoord.DiskSpaceByVolume()
	if walVol.Known && walVol.TotalBytes > 0 {
		return walVol.FreeBytes, walVol.TotalBytes, true
	}
	if w := n.walCoord.WAL(); w != nil {
		if free, total, ok := w.DiskSpace(); ok && total > 0 {
			return free, total, true
		}
	}
	return 0, 0, false
}

// walSoftWatermarkBytes returns the auto-derived (or overridden) node-wide WAL
// byte watermark above which mounted Run shards eagerly flush pinning runs to
// cold storage to bound recovery WAL size.
func (n *Node) walSoftWatermarkBytes() int64 {
	if n.cfg.WALSoftWatermarkBytes < 0 {
		return 0
	}
	if n.cfg.WALSoftWatermarkBytes > 0 {
		return n.cfg.WALSoftWatermarkBytes
	}
	segBytes := n.cfg.WALSegmentBytes
	if segBytes <= 0 {
		segBytes = wal.DefaultSegmentBytes
	}
	keepReplay := max(n.cfg.WALKeepReplayBytes, 0)
	twoSegs := satMulInt64(2, segBytes)
	keepFloor := satAddInt64(keepReplay, twoSegs)

	freeBytes, totalBytes, known := n.walVolumeSpace()
	if !known {
		// Synthetic/SimFS or unprobed volume: keep engine default (at least
		// WALKeepReplayBytes + 2*segBytes) so tests remain deterministic.
		return max(engine.DefaultWALCheckpointBudget, keepFloor)
	}
	// Auto-derive from WAL volume geometry:
	//   min(5% of total volume, 12.5% of current free space),
	// capped at DefaultWALSoftWatermarkMaxBytes (4 GiB) and at most half of
	// the stuck-fence byte cap so eager Run-shard flushing activates before
	// fenced-follower escalation or OverloadDiskFull.
	totalShare := int64(min(totalBytes/20, uint64(math.MaxInt64)))
	freeShare := int64(min(freeBytes/8, uint64(math.MaxInt64)))
	target := min(totalShare, freeShare)

	ceiling := DefaultWALSoftWatermarkMaxBytes
	if n.cfg.StuckFenceEscalateBytes > 0 {
		half := max(n.cfg.StuckFenceEscalateBytes/2, 1)
		if half < ceiling {
			ceiling = half
		}
	} else if n.cfg.StuckFenceEscalateBytes == 0 {
		fenceCap := min(max(int64(min(freeBytes/10, uint64(math.MaxInt64))), DefaultStuckFenceEscalateMinBytes), DefaultStuckFenceEscalateMaxBytes)
		half := max(fenceCap/2, 1)
		if half < ceiling {
			ceiling = half
		}
	}
	// Never set the watermark below WALKeepReplayBytes + 2*segBytes, because
	// WAL.Reclaim intentionally retains WALKeepReplayBytes and a lower budget
	// would cause FlushForWALBudget to thrash on unreclaimable segments.
	if keepReplay > 0 && ceiling < keepFloor {
		ceiling = keepFloor
	}

	minFloor := max(twoSegs, min(engine.DefaultWALCheckpointBudget, totalShare))
	if keepReplay > 0 && minFloor < keepFloor {
		minFloor = keepFloor
	}
	if minFloor > ceiling {
		minFloor = ceiling
	}
	return min(max(target, minFloor), ceiling)
}

// walFastReclaimThresholdBytes returns the retained sealed-WAL byte threshold
// at which walReclaimLoop runs lightweight fast unlinking/blocker-kicks
// instead of waiting the full 30s period.
func (n *Node) walFastReclaimThresholdBytes() int64 {
	segBytes := n.cfg.WALSegmentBytes
	if segBytes <= 0 {
		segBytes = wal.DefaultSegmentBytes
	}
	keepReplay := max(n.cfg.WALKeepReplayBytes, 0)
	keepFloor := satAddInt64(keepReplay, satMulInt64(2, segBytes))
	threshold := max(satMulInt64(4, segBytes), keepFloor)
	if wm := n.walSoftWatermarkBytes(); wm > 0 && wm < threshold {
		threshold = wm
	}
	if keepReplay > 0 && threshold < keepFloor {
		threshold = keepFloor
	}
	return threshold
}

func (n *Node) walAboveFastReclaimThreshold() bool {
	var bytes int64
	sealed := false
	for _, coord := range n.walCoordinators() {
		if w := coord.WAL(); w != nil && !w.Halted() {
			st := w.Stats()
			bytes = satAddInt64(bytes, st.CurrentDiskBytes)
			sealed = sealed || st.SealedSegments > 0
		}
	}
	return sealed && bytes >= n.walFastReclaimThresholdBytes()
}

// syncRunWALBudgets uses the WAL volume for checkpoint limits and the
// data volume for defrag.  either volume can fill while the other stays free.
func (n *Node) syncRunWALBudgets() {
	if n.walCoord == nil {
		return
	}
	n.runWALBudgetMu.Lock()
	defer n.runWALBudgetMu.Unlock()
	wm := n.stripeCheckpointBudget()
	snap := n.replicasSnap.Load()
	if snap == nil {
		return
	}
	free, total, _ := n.walCoord.DataDiskSpaceSnapshot()
	for _, ms := range *snap {
		if ms.eng == nil {
			continue
		}
		ms.eng.SetDefragDiskSpace(free, total)
		if !ms.eng.HasCustomWALCheckpointBudget() && ms.eng.WALCheckpointBudget() != wm {
			ms.eng.SetWALCheckpointBudget(wm)
		}
	}
}

func shouldKickRunWALBudget(ms *mountedShard, wst wal.Stats) bool {
	if ms == nil || ms.eng == nil {
		return false
	}
	rt := ms.eng.Runtime()
	if rt == nil || rt.NeedsCatchup() || rt.Installing() || rt.UnhealthyError() != nil {
		return false
	}
	// a fenced former primary can contain applied records that a truncate
	// removes.  it does not flush them.
	if rt.Fenced() && rt.AppliedLSN() > rt.CommittedLSN() {
		return false
	}
	budget := ms.eng.WALCheckpointBudget()
	if budget <= 0 || wst.CurrentDiskBytes <= budget {
		return false
	}
	if wst.SealedSegments > 0 {
		cutoff := rt.WALExcessSealedMaxLSN(budget)
		if cutoff == 0 {
			return false
		}
		if minPin := rt.MinActivePinLSN(); minPin > 0 {
			if minPin <= 1 {
				return false
			}
			if cutoff > minPin-1 {
				cutoff = minPin - 1
			}
		}
		return rt.CheckpointLSN() < cutoff
	}
	if rt.WALPerShardLSN() && rt.WALRetainedBytes() == 0 {
		return false
	}
	if minPin := rt.MinActivePinLSN(); minPin > 0 {
		if minPin <= 1 || rt.CheckpointLSN() >= minPin-1 {
			return false
		}
	}
	return true
}

func (n *Node) kickWALBudgetRunShardsIfOverWatermark() {
	snap := n.replicasSnap.Load()
	if snap == nil {
		return
	}
	for _, coord := range n.walCoordinators() {
		w := coord.WAL()
		if w == nil || w.Halted() {
			continue
		}
		wst := w.Stats()
		blocker := wst.ReclaimBlockedBy
		if blocker.Reason == "floor" {
			if ms := (*snap)[blocker.ShardID]; shouldKickRunWALBudget(ms, wst) {
				ms.eng.KickWALBudgetFlush()
			}
		}
		for sid, ms := range *snap {
			if ms.eng == nil || (blocker.Reason == "floor" && sid == blocker.ShardID) || n.WALCoordinatorForShard(sid) != coord {
				continue
			}
			if shouldKickRunWALBudget(ms, wst) {
				ms.eng.KickWALBudgetFlush()
			}
		}
	}
}

func (n *Node) reclaimShardWAL(parent context.Context, store contextReclaimableStore) error {
	var ctx context.Context
	var cancel context.CancelFunc
	if n.clock != nil {
		ctx, cancel = withClockTimeout(parent, n.clock, defaultShardReclaimTimeout)
	} else {
		ctx, cancel = context.WithTimeout(parent, defaultShardReclaimTimeout)
	}
	defer cancel()
	return clockTimeoutErr(ctx, parent, store.ReclaimWALContext(ctx))
}

// reclaimSharedWALFast checks only the shard that blocked the oldest segment
// and shards that released a pin.  other shards can wait for the full pass.
func (n *Node) reclaimSharedWALFast() (int, error) {
	if n.walCoord == nil || n.isClosed() {
		return 0, nil
	}
	targets := n.walUnpinnedShards.TakeDirty(nil)
	var blockers [MaxWALStripes]wal.ReclaimBlocker
	for i, c := range n.walCoordinators() {
		if w := c.WAL(); w != nil && !w.Halted() {
			b := w.ReclaimBlockedBy()
			blockers[i] = b
			if b.Reason == "floor" && !slices.Contains(targets, b.ShardID) {
				targets = append(targets, b.ShardID)
			}
		}
	}
	var replicas []*mountedShard
	if snap := n.replicasSnap.Load(); snap != nil {
		for _, sid := range targets {
			if ms := (*snap)[sid]; ms != nil {
				replicas = append(replicas, ms)
			}
		}
	}

	reclaimed, err := n.reclaimWALShards(replicas, true)
	// several shards can block one segment.  keep the fast interval
	// when the next shard takes its turn before any file is removed.
	if reclaimed == 0 {
		for i, c := range n.walCoordinators() {
			if w := c.WAL(); w != nil && !w.Halted() {
				if next := w.ReclaimBlockedBy(); next.Reason == "floor" && next != blockers[i] {
					n.fastReclaimResetBackoff.Store(true)
					break
				}
			}
		}
	}
	return reclaimed, err
}

func (n *Node) wakeReport() {
	select {
	case n.reportWakeCh <- struct{}{}:
	default:
	}
}

func (n *Node) stuckFenceByteCap() int64 {
	if n.cfg.StuckFenceEscalateBytes < 0 {
		return 0
	}
	if n.cfg.StuckFenceEscalateBytes > 0 {
		return n.cfg.StuckFenceEscalateBytes
	}
	walPath := n.cfg.WALDir
	if walPath == "" {
		walPath = n.cfg.DataDir
	}
	var diskFree uint64
	if walPath != "" {
		diskFree, _ = n.probeDiskSpaceForPath(walPath)
	}
	return min(max(int64(min(diskFree/10, uint64(math.MaxInt64))), DefaultStuckFenceEscalateMinBytes), DefaultStuckFenceEscalateMaxBytes)
}

// stuckFenceMinBytesFence is the time an InSync follower must be fenced before
// the byte trigger reports it Stuck.  without it, a fence for a truncate on a
// term change reports Stuck at once and the controller removes the follower
// from InSync.
func (n *Node) stuckFenceMinBytesFence() time.Duration {
	return n.stuckFenceTimeCap() / 10
}

func (n *Node) stuckFenceTimeCap() time.Duration {
	if n.cfg.StuckFenceEscalateAfter < 0 {
		return 0
	}
	if n.cfg.StuckFenceEscalateAfter > 0 {
		return n.cfg.StuckFenceEscalateAfter
	}
	return DefaultStuckFenceEscalateAfter
}

func (n *Node) isShardPinningWALAbove(shardID uint32, safeLSN uint64, byteCap int64) bool {
	if n.walCoord == nil || byteCap <= 0 {
		return false
	}
	w := n.shardWAL(shardID)
	if w == nil {
		return false
	}
	effMax := w.ShardExcessSealedMaxLSN(shardID, byteCap)
	return effMax > 0 && effMax >= safeLSN
}

type fencedShardAssessment struct {
	eligibleForStuck    bool
	eligibleForEscalate bool
	triggered           bool
	triggerReason       string
	fencedDur           time.Duration
	fenceGen            uint64
	fenceTimerGen       uint64
	safeLSN             uint64
	byteCap             int64
	shardRow            ShardRow
}

func (n *Node) resetFencedTracking(ms *mountedShard) {
	ms.catchupMu.Lock()
	ms.fencedTracked = false
	ms.fencedRetry = false
	ms.fencedRetryLSN = 0
	ms.fencedSinceMono = 0
	ms.fencedSafeLSN = 0
	ms.fencedAppliedLSN = 0
	ms.pinnedTracked = false
	ms.pinnedSinceMono = 0
	ms.catchupMu.Unlock()
	ms.stuckFenced.Store(false)
}

// a new fence can start at the same LSN.  an old timeout must not
// cancel its catchup, even if both timers started on the same clock tick.
func (ms *mountedShard) startFenceTimerLocked(nowMono time.Duration) {
	if !ms.fencedTracked {
		ms.fenceGen++
	}
	ms.fenceTimerGen++
	ms.fencedTracked = true
	ms.fencedSinceMono = nowMono
}

func (ms *mountedShard) recordCatchupFailure() {
	store := ms.mountedStore()
	if store == nil || !store.IsFenced() || ms.replica.storeNeedsCatchup() {
		return
	}
	ms.catchupMu.Lock()
	// a failed replay can finish before the first reclaim pass.
	// later installs must not hide the time already spent fenced.
	if !ms.fencedTracked {
		ms.startFenceTimerLocked(ms.replica.cfg.Clock.MonoNow())
	}
	ms.fencedRetry = true
	applied := store.AppliedLSN()
	ms.fencedRetryLSN = max(ms.fencedRetryLSN, applied)
	ms.fencedAppliedLSN = max(ms.fencedAppliedLSN, applied)
	ms.catchupMu.Unlock()
}

func (n *Node) assessFencedShard(
	ms *mountedShard,
	tbl *Table,
	nowMono time.Duration,
	byteCap int64,
	timeCap time.Duration,
) fencedShardAssessment {
	if ms == nil || ms.replica == nil || tbl == nil || n.walCoord == nil || n.walCoord.WAL() == nil {
		if ms != nil {
			n.resetFencedTracking(ms)
		}
		return fencedShardAssessment{}
	}
	store := ms.mountedStore()
	if store == nil {
		n.resetFencedTracking(ms)
		return fencedShardAssessment{}
	}
	sr, ok := tbl.Shard(ms.shardID)
	if !ok {
		n.resetFencedTracking(ms)
		return fencedShardAssessment{}
	}
	if store.IsFenced() {
		ms.unfenceReclaimNotified.Store(false)
	}
	// never report Stuck or escalate a primary, a promoting replica, a shard
	// with no primary, a planned transfer participant, an unfenced shard, or a
	// store that already needs catchup.  the follower receiver latch does not
	// count.  every failed catchup sets it after the fence, and a fenced
	// follower that skips on it pins the shared WAL until the disk is full.
	if sr.Primary == "" ||
		sr.Primary == n.cfg.NodeID ||
		ms.replica.Mode() == ModePrimary ||
		ms.replica.IsPromoting() ||
		ms.replica.HasPlannedTransfer(0) ||
		!store.IsFenced() {
		n.resetFencedTracking(ms)
		return fencedShardAssessment{}
	}
	safeLSN, registered := n.WALCoordinatorForShard(ms.shardID).EffectiveSafeLSN(ms.shardID)
	esc, ok := store.(stuckFencedEscalatableStore)
	if !registered || ms.replica.storeNeedsCatchup() || (ok && esc.NeedsCatchup()) {
		// a snapshot retry removes the shard from the WAL during install.
		// keep the fence time but do not escalate an incomplete install.
		ms.catchupMu.Lock()
		if !ms.fencedRetry {
			ms.fencedTracked = false
		}
		// the shard pins nothing while it installs.  the grace starts again
		// at the next assessment that finds it over the byte trigger.
		ms.pinnedTracked = false
		ms.catchupMu.Unlock()
		ms.stuckFenced.Store(false)
		return fencedShardAssessment{}
	}

	pinned := byteCap > 0 && n.isShardPinningWALAbove(ms.shardID, safeLSN, byteCap)

	ms.catchupMu.Lock()
	applied := store.AppliedLSN()
	progress := safeLSN > ms.fencedSafeLSN || applied > ms.fencedAppliedLSN
	if ms.fencedRetry {
		// a new WAL floor can still be below the last record applied.
		// restart the timer only after the retry passes that record.
		progress = applied > ms.fencedRetryLSN
		ms.fencedRetryLSN = max(ms.fencedRetryLSN, applied)
	}
	if !ms.fencedTracked || progress {
		ms.startFenceTimerLocked(nowMono)
		ms.fencedSafeLSN = safeLSN
		ms.fencedAppliedLSN = applied
	}
	if !pinned {
		ms.pinnedTracked = false
	} else if !ms.pinnedTracked {
		ms.pinnedTracked = true
		ms.pinnedSinceMono = nowMono
	}
	fencedDur := nowMono - ms.fencedSinceMono
	pinnedDur := nowMono - ms.pinnedSinceMono
	fenceGen, timerGen := ms.fenceGen, ms.fenceTimerGen
	ms.catchupMu.Unlock()

	inProtectedSet := slices.Contains(sr.InSync, n.cfg.NodeID) ||
		slices.Contains(sr.PreBarrierInSync, n.cfg.NodeID) ||
		slices.Contains(sr.Expanding, n.cfg.NodeID)

	var (
		triggered     bool
		triggerReason string
	)
	bytesAllowed := !inProtectedSet || pinnedDur >= n.stuckFenceMinBytesFence()
	if pinned && bytesAllowed {
		triggered = true
		triggerReason = "bytes"
	} else if timeCap > 0 && fencedDur >= timeCap {
		triggered = true
		triggerReason = "time"
	}

	ms.stuckFenced.Store(triggered)
	return fencedShardAssessment{
		eligibleForStuck:    true,
		eligibleForEscalate: !inProtectedSet,
		triggered:           triggered,
		triggerReason:       triggerReason,
		fencedDur:           fencedDur,
		fenceGen:            fenceGen,
		fenceTimerGen:       timerGen,
		safeLSN:             safeLSN,
		byteCap:             byteCap,
		shardRow:            sr,
	}
}

// a retry can install a snapshot while reclaim waits for reconcileMu.
// check the install state under catchupMu before canceling the copy.
func (n *Node) fenceTriggerCurrentLocked(ms *mountedShard, st fencedShardAssessment) bool {
	if !ms.fencedTracked || ms.fenceGen != st.fenceGen {
		return false
	}
	store := ms.mountedStore()
	if store == nil || !store.IsFenced() {
		return false
	}
	safeLSN, registered := n.WALCoordinatorForShard(ms.shardID).EffectiveSafeLSN(ms.shardID)
	if !registered {
		return false
	}
	if rt := ms.replica.storeRuntime(); rt != nil && (rt.Wiping() || rt.Installing()) {
		return false
	}
	if ms.replica.storeNeedsCatchup() {
		return false
	}
	if st.triggerReason == "bytes" {
		// decide on the WAL floor of now.  replay, a report or a floor that
		// moves a little do not stop the escalation while the shard still
		// pins more than the cap, else the pinned segments can fill the disk.
		return n.isShardPinningWALAbove(ms.shardID, safeLSN, st.byteCap)
	}
	if ms.fenceTimerGen != st.fenceTimerGen {
		return false
	}
	applied := store.AppliedLSN()
	// a failed replay can raise the applied LSN without restarting the timer.
	if ms.fencedRetry {
		return applied <= ms.fencedRetryLSN
	}
	return applied <= ms.fencedAppliedLSN && safeLSN <= ms.fencedSafeLSN
}

func (n *Node) fencedEscalationTarget(ms *mountedShard, st fencedShardAssessment) (ShardRow, stuckFencedEscalatableStore) {
	n.mu.RLock()
	mounted := !n.closed && n.replicas[ms.shardID] == ms
	n.mu.RUnlock()
	if !mounted {
		n.resetFencedTracking(ms)
		return ShardRow{}, nil
	}
	tbl := n.currentTable()
	sr, ok := tbl.Shard(ms.shardID)
	mode := ms.replica.Mode()
	if !ok || sr.Primary == "" || sr.Primary == n.cfg.NodeID ||
		!slices.Contains(sr.Replicas, n.cfg.NodeID) ||
		slices.Contains(sr.InSync, n.cfg.NodeID) ||
		slices.Contains(sr.PreBarrierInSync, n.cfg.NodeID) ||
		slices.Contains(sr.Expanding, n.cfg.NodeID) ||
		mode == ModePrimary || mode == ModeStopped ||
		ms.replica.IsPromoting() || ms.replica.HasPlannedTransfer(0) {
		n.resetFencedTracking(ms)
		return ShardRow{}, nil
	}
	if sr.Primary != st.shardRow.Primary || sr.Term != st.shardRow.Term || sr.PrimaryBootID != st.shardRow.PrimaryBootID {
		return ShardRow{}, nil
	}
	// a silent primary can leave this follower as the only election candidate.
	// a full WAL disk stops all shards, so the byte limit still applies.
	if st.triggerReason == "bytes" {
		safeLSN, registered := n.WALCoordinatorForShard(ms.shardID).EffectiveSafeLSN(ms.shardID)
		if !registered || !n.isShardPinningWALAbove(ms.shardID, safeLSN, st.byteCap) {
			return ShardRow{}, nil
		}
	} else {
		maxAge := max(tbl.LeaseTTL(), 2*defaultIdleHeartbeatInterval)
		if !ms.replica.heardFromPrimary(sr.Term, n.clock.MonoNow(), maxAge) {
			return ShardRow{}, nil
		}
	}
	esc, _ := ms.mountedStore().(stuckFencedEscalatableStore)
	return sr, esc
}

func (n *Node) escalateStuckFencedShard(ms *mountedShard, st fencedShardAssessment) bool {
	if !st.eligibleForEscalate || !st.triggered {
		return false
	}
	n.reconcileMu.Lock()
	defer n.reconcileMu.Unlock()
	return n.escalateStuckFencedShardLocked(ms, st)
}

// escalateStuckFencedShardLocked checks the fence before canceling catchup
// and again before it releases the WAL.  the caller holds reconcileMu.
func (n *Node) escalateStuckFencedShardLocked(ms *mountedShard, st fencedShardAssessment) bool {
	if !st.eligibleForEscalate || !st.triggered {
		return false
	}
	if _, esc := n.fencedEscalationTarget(ms, st); esc == nil {
		return false
	}
	ms.catchupMu.Lock()
	if !n.fenceTriggerCurrentLocked(ms, st) {
		ms.catchupMu.Unlock()
		return false
	}
	canceledCatchup := false
	if ms.catchupCancel != nil {
		canceledCatchup = true
		ms.catchupCancel()
		ms.catchupCancel = nil
	}
	ms.catchupMu.Unlock()
	ms.catchupWG.Wait()

	escalatedSuccess := false
	defer func() {
		if !canceledCatchup || escalatedSuccess {
			return
		}
		// Escalation aborted after canceling an active catchup; restart
		// catchup if the shard is still a mounted fenced follower that needs it.
		n.mu.RLock()
		mounted := !n.closed && n.replicas[ms.shardID] == ms
		n.mu.RUnlock()
		if !mounted {
			return
		}
		tbl := n.currentTable()
		sr, ok := tbl.Shard(ms.shardID)
		if !ok || sr.Primary == "" || sr.Primary == n.cfg.NodeID || !slices.Contains(sr.Replicas, n.cfg.NodeID) {
			return
		}
		mode := ms.replica.Mode()
		if mode == ModePrimary || mode == ModeStopped || ms.replica.IsPromoting() || ms.replica.HasPlannedTransfer(0) {
			return
		}
		store := ms.mountedStore()
		if store == nil || !store.IsFenced() {
			return
		}
		if ms.replica.NeedsCatchup() || !slices.Contains(sr.InSync, n.cfg.NodeID) {
			n.maybeStartCatchup(ms, sr)
		}
	}()

	// a pending apply can finish or a new fence can start during the wait.
	sr, esc := n.fencedEscalationTarget(ms, st)
	if esc == nil {
		return false
	}
	ms.catchupMu.Lock()
	current := n.fenceTriggerCurrentLocked(ms, st)
	ms.catchupMu.Unlock()
	if !current {
		return false
	}
	escalated, err := esc.EscalateStuckFenced()
	if err != nil {
		if !errors.Is(err, engine.ErrEngineClosed) {
			n.log().Warn("cluster: failed to escalate stuck fenced follower; keeping shared WAL pinned",
				"node_id", n.cfg.NodeID,
				"shard_id", ms.shardID,
				"shard_kind", shardKindNames[shardKindIndex(ms.kind)],
				"trigger", st.triggerReason,
				"err", err,
			)
		}
		return false
	}
	if !escalated {
		// Store was concurrently unfenced, escalated, or began installing.
		return false
	}
	if f := ms.replica.Follower(); f != nil {
		f.SetNeedsCatchup(true)
	}
	n.resetFencedTracking(ms)
	n.metrics.recordStuckFencedEscalation(ms.kind, st.triggerReason)
	n.log().Warn("cluster: escalated stuck fenced follower to needs-catchup to reclaim shared WAL",
		"node_id", n.cfg.NodeID,
		"shard_id", ms.shardID,
		"shard_kind", shardKindNames[shardKindIndex(ms.kind)],
		"trigger", st.triggerReason,
		"fenced_duration", st.fencedDur,
		"primary", sr.Primary,
	)
	n.wakeReport()
	escalatedSuccess = true
	n.maybeStartCatchup(ms, sr)
	return true
}

func (n *Node) evaluateFencedWALPinning(replicas []*mountedShard) {
	tbl := n.tablePtr.Load()
	if tbl == nil || n.walCoord == nil || n.walCoord.WAL() == nil {
		return
	}
	nowMono := n.clock.MonoNow()
	byteCap := n.stuckFenceByteCap()
	timeCap := n.stuckFenceTimeCap()
	if byteCap <= 0 && timeCap <= 0 {
		return
	}
	wakeReport := false
	for _, ms := range replicas {
		st := n.assessFencedShard(ms, tbl, nowMono, byteCap, timeCap)
		if !st.triggered {
			continue
		}
		if st.eligibleForEscalate {
			n.escalateStuckFencedShard(ms, st)
		} else {
			// a follower in InSync, PreBarrierInSync or Expanding reports Stuck
			// now, so the controller removes it from InSync.
			wakeReport = true
		}
	}
	if wakeReport {
		n.wakeReport()
	}
}

// fanoutRuntimeDirty copies each mark to every pass before any pass can drain
// it.
func (n *Node) fanoutRuntimeDirty() {
	n.dirtyFanoutMu.Lock()
	n.dirtyScratch = n.runtimeDirty.TakeDirty(n.dirtyScratch[:0])
	for _, id := range n.dirtyScratch {
		n.reclaimDirty.MarkDirty(id)
		n.commitDirty.MarkDirty(id)
		n.sweepDirty.MarkDirty(id)
		n.queueLeaderDirty.MarkDirty(id)
		n.queueMaintDirty.MarkDirty(id)
	}
	n.dirtyFanoutMu.Unlock()
}

// ReclaimSharedWAL checks marked KV and queue shards and all run and
// idempotency shards.  a segment stays on disk until every shard using it
// releases its records.  nodes without a WAL still expire idempotency keys.
func (n *Node) ReclaimSharedWAL() (int, error) {
	var replicas []*mountedShard
	if n.dirtyTrackingEnabled {
		n.fanoutRuntimeDirty()
		dirtyIDs := n.reclaimDirty.TakeDirty(nil)

		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return 0, ErrReplicaClosed
		}
		replicas = make([]*mountedShard, 0, len(dirtyIDs)+len(n.nonRuntimeShards))
		for _, id := range dirtyIDs {
			if ms := n.replicas[id]; ms != nil && (ms.kvGroup != nil || ms.queue != nil || ms.queueGroup != nil || ms.idem != nil || ms.eng != nil) {
				replicas = append(replicas, ms)
			}
		}
		for _, ms := range n.nonRuntimeShards {
			replicas = append(replicas, ms)
		}
		n.mu.RUnlock()
	} else {
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return 0, ErrReplicaClosed
		}
		replicas = make([]*mountedShard, 0, len(n.replicas))
		for _, ms := range n.replicas {
			replicas = append(replicas, ms)
		}
		n.mu.RUnlock()
	}

	if n.walCoord == nil {
		for _, ms := range replicas {
			if ms.idem != nil {
				ms.idem.SweepExpired()
				if ms.idem.HasSweepableData() {
					n.reclaimDirty.MarkDirty(ms.shardID)
				}
			}
		}
		return 0, nil
	}

	return n.reclaimWALShards(replicas, false)
}

// prioritizeWALBlockers groups dirty shards that hold the same segment.
// the coordinator checks resets, truncations and pins before deletion.
// the spans only set the checkpoint order so the group shares one wal.ckpt write.
func (n *Node) prioritizeWALBlockers(replicas []*mountedShard, blocker wal.ReclaimBlocker) int {
	if blocker.Reason != "floor" || len(replicas) < 2 {
		return 0
	}
	first := slices.IndexFunc(replicas, func(ms *mountedShard) bool { return ms.shardID == blocker.ShardID })
	if first < 0 {
		return 0
	}
	replicas[0], replicas[first] = replicas[first], replicas[0]
	limits := n.shardWAL(blocker.ShardID).ReclaimLimits(blocker.SegmentID)
	end := 1
	for i := 1; i < len(replicas); i++ {
		id := replicas[i].shardID
		limit, ok := limits[id]
		if !ok {
			continue
		}
		if safe, registered := n.WALCoordinatorForShard(id).EffectiveSafeLSN(id); registered && safe <= limit {
			replicas[end], replicas[i] = replicas[i], replicas[end]
			end++
		}
	}
	return end
}

func (n *Node) reclaimStripe(parentCtx context.Context, coord *wal.NodeWALCoordinator, replicas []*mountedShard, fast bool) (int, error) {
	w := coord.WAL()
	if w == nil {
		return 0, nil
	}
	blocker := w.ReclaimBlockedBy()
	groupEnd := n.prioritizeWALBlockers(replicas, blocker)

	var firstErr error
	var reclaimed int
	reclaim := func() error {
		count, err := coord.Reclaim(n.stripeReplayBytes())
		reclaimed += count
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return err
	}
	lastReclaim, _ := n.clockTimes()
	for i, ms := range replicas {
		if w.Halted() || parentCtx.Err() != nil {
			break
		}
		store := ms.mountedStore()
		if fast {
			if _, ok := store.(contextReclaimableStore); !ok {
				continue
			}
			// a checkpoint cannot free a segment that a snapshot still needs.
			if provider, ok := store.(runtimeProviderStore); ok && blocker.Reason == "floor" && ms.shardID == blocker.ShardID {
				if rt := provider.Runtime(); rt != nil {
					if pin := rt.MinActivePinLSN(); pin > 0 && pin <= blocker.MaxLSN {
						continue
					}
				}
			}
		} else {
			n.reclaimVisitedShards.Add(1)
		}
		var shardErr error
		switch s := store.(type) {
		case contextReclaimableStore:
			shardErr = n.reclaimShardWAL(parentCtx, s)
		case replayReclaimableStore:
			_, shardErr = s.ReclaimWAL(n.stripeReplayBytes())
		case reclaimableStore:
			shardErr = s.ReclaimWAL()
		}
		if errors.Is(shardErr, engine.ErrEngineClosed) {
			shardErr = nil
		}
		if shardErr != nil {
			if firstErr == nil {
				firstErr = shardErr
			}
			if errors.Is(shardErr, context.DeadlineExceeded) {
				n.log().Warn("cluster: shard wal reclaim timed out",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"timeout", defaultShardReclaimTimeout,
					"err", shardErr)
			}
		}
		if fast {
			if shardErr != nil {
				n.reclaimDirty.MarkDirty(ms.shardID)
			}
			if ms.queueGroup != nil && ms.queueGroup.HasMaintenanceWork() {
				n.queueMaintDirty.MarkDirty(ms.shardID)
			}
		} else if ms.kvGroup != nil && (shardErr != nil || ms.kvGroup.HasPendingReclaim() || ms.kvGroup.HasPendingApply()) {
			n.reclaimDirty.MarkDirty(ms.shardID)
		} else if ms.queue != nil && (shardErr != nil || ms.queue.HasPendingReclaim() || ms.queue.HasPendingApply()) {
			n.reclaimDirty.MarkDirty(ms.shardID)
		} else if ms.queueGroup != nil {
			if shardErr != nil || ms.queueGroup.HasPendingReclaim() || ms.queueGroup.HasPendingApply() {
				n.reclaimDirty.MarkDirty(ms.shardID)
			}
			if ms.queueGroup.HasMaintenanceWork() {
				n.queueMaintDirty.MarkDirty(ms.shardID)
			}
		} else if ms.idem != nil && (shardErr != nil || ms.idem.HasPendingReclaim() || ms.idem.HasSweepableData()) {
			n.reclaimDirty.MarkDirty(ms.shardID)
		} else if ms.eng != nil {
			rt := ms.eng.Runtime()
			if shardErr != nil || (rt != nil && (rt.HasPendingReclaim() || rt.AppliedLSN() < rt.CommittedLSN())) {
				n.reclaimDirty.MarkDirty(ms.shardID)
			}
		}

		if i+1 == len(replicas) {
			break
		}
		ready := false
		if i+1 == groupEnd {
			safe, registered := coord.EffectiveSafeLSN(blocker.ShardID)
			ready = registered && safe > blocker.MaxLSN
		}
		// release the first group immediately.  batch later groups by
		// time so a series of single-shard segments shares wal.ckpt syncs.
		now, _ := n.clockTimes()
		if ready || now-lastReclaim >= defaultFastWALReclaimInterval {
			groupEnd = 0
			if reclaim() == nil {
				blocker = w.ReclaimBlockedBy()
				n.prioritizeWALBlockers(replicas[i+1:], blocker)
			}
			lastReclaim, _ = n.clockTimes()
		}
	}
	if !w.Halted() || firstErr == nil {
		reclaim()
	}
	return reclaimed, firstErr
}

func (n *Node) reclaimWALShards(replicas []*mountedShard, fast bool) (int, error) {
	parentCtx := n.nodeCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	reclaimed, firstErr := n.reclaimStripes(parentCtx, replicas, fast)
	if !fast {
		n.evaluateFencedWALPinning(replicas)
	}
	n.kickWALBudgetRunShardsIfOverWatermark()
	if fast && firstErr == nil {
		if n.walReclaimWarn != nil {
			if recovered, prevConsec, suppressed := n.walReclaimWarn.Succeed(); recovered {
				n.log().Info("cluster: shared wal reclaim recovered",
					"node_id", n.cfg.NodeID,
					"reclaimed_segments", reclaimed,
					"prev_consecutive_errs", prevConsec,
					"suppressed", suppressed,
				)
			}
		}
		return reclaimed, nil
	}
	if firstErr != nil {
		result := "err"
		if errors.Is(firstErr, context.DeadlineExceeded) {
			result = "timeout"
		}
		n.walReclaimErrors.Add(1)
		metrics.IncrStatestoreWALReclaimsCounter(parentCtx, 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"result": result},
		})
		if parentCtx.Err() == nil && !n.isClosed() && n.walReclaimWarn != nil {
			mono, wall := n.clockTimes()
			if shouldLog, consecutive, suppressed := n.walReclaimWarn.Fail(mono, wall, firstErr); shouldLog {
				n.log().Warn("cluster: shared wal reclaim failed",
					"node_id", n.cfg.NodeID,
					"result", result,
					"consecutive_errs", consecutive,
					"suppressed", suppressed,
					"err", firstErr,
				)
			}
		}
	} else {
		metrics.IncrStatestoreWALReclaimsCounter(parentCtx, 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"result": "ok"},
		})
		if n.walReclaimWarn != nil {
			if recovered, prevConsec, suppressed := n.walReclaimWarn.Succeed(); recovered {
				n.log().Info("cluster: shared wal reclaim recovered",
					"node_id", n.cfg.NodeID,
					"reclaimed_segments", reclaimed,
					"prev_consecutive_errs", prevConsec,
					"suppressed", suppressed,
				)
			}
		}
	}
	return reclaimed, firstErr
}

// SendReport builds a NodeReport for all locally mounted shards, records the
// local monotonic start timestamp before sending, submits the report to the
// Coordinator (forwarding to the Raft leader if necessary), and delivers the
// monotonic lease renewal to every mounted Replica.
func (n *Node) SendReport(ctx context.Context) (ReportReply, error) {
	if n.coord == nil {
		return ReportReply{}, errors.New("cluster: node has no coordinator")
	}
	if !n.registered.Load() {
		n.maybeRegisterNode(ctx)
	}

	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return ReportReply{}, ErrReplicaClosed
	}
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		replicas = append(replicas, ms)
	}
	var knownVer uint64
	if curTbl := n.tablePtr.Load(); curTbl != nil {
		knownVer = curTbl.Version
	}
	n.mu.RUnlock()

	var diskFree, diskTotal uint64
	if n.walCoord != nil && n.cfg.diskAdmissionEnabled() {
		n.refreshDiskSpace()
		diskFree, diskTotal, _ = n.walCoord.DiskSpaceSnapshot()
	}
	if diskFree == 0 && diskTotal == 0 && n.cfg.DataDir != "" {
		diskFree, diskTotal = diskSpaceForPath(n.cfg.DataDir)
	}

	// Capture local monotonic timestamp strictly BEFORE calling Coordinator.Report
	// so delayed responses shorten remaining lease time rather than extending it.
	reqStartMono := n.clock.MonoNow()
	tblSnap := n.tablePtr.Load()
	byteCap := n.stuckFenceByteCap()
	timeCap := n.stuckFenceTimeCap()
	shards := make(map[uint32]ShardReport, len(replicas))
	for _, ms := range replicas {
		sr := ms.replica.BuildReport()
		hasData := ms.replica.HasLocalData()
		sr.HasLocalData = &hasData
		if byteCap > 0 || timeCap > 0 {
			if st := n.assessFencedShard(ms, tblSnap, reqStartMono, byteCap, timeCap); st.triggered {
				sr.Stuck = true
			}
		}
		shards[ms.shardID] = sr
	}
	rep := NodeReport{
		NodeID:            n.cfg.NodeID,
		BootID:            n.cfg.BootID,
		SentMono:          reqStartMono,
		KnownTableVersion: knownVer,
		DiskFreeBytes:     diskFree,
		DiskTotalBytes:    diskTotal,
		Shards:            shards,
	}

	// a reply after LeaseTTL renews no lease, so the report ends then.  the
	// forward to the Raft leader ends after a third of LeaseTTL, and the next
	// report reads the leader address again.  a frozen leader then cannot stop
	// the renewals after Raft elects a new leader.
	leaseTTL := n.currentTable().LeaseTTL()
	reportCtx, cancelReport := withClockTimeout(ctx, n.clock, leaseTTL)
	defer cancelReport()
	reply, err := n.coord.Report(reportCtx, rep)
	var (
		forwardRPCErr error
		noLeader      bool
	)
	if err != nil && errors.Is(err, ErrNotLeader) {
		leaderAddr := n.coord.LeaderAddr()
		if leaderAddr == "" {
			noLeader = true
		} else if leaderAddr != n.cfg.Addr && n.transport != nil {
			reqBytes, encErr := EncodeReportReq(rep)
			if encErr == nil {
				callCtx, cancelCall := withClockTimeout(reportCtx, n.clock, leaseTTL/3)
				respID, respBytes, rpcErr := n.transport.CallBulk(callCtx, leaderAddr, MsgReportReq, reqBytes)
				cancelCall()
				if rpcErr == nil && respID == MsgReportResp {
					reply, err = DecodeReportResp(respBytes)
				} else if rpcErr != nil {
					forwardRPCErr = rpcErr
				}
			}
		}
	}
	if err != nil {
		n.metrics.recordLeaseRenewal(false, max((n.clock.MonoNow()-reqStartMono).Milliseconds(), 0))
		reason := classifyLeaseRenewalError(err, forwardRPCErr, noLeader)
		metrics.IncrStatestoreLeaseRenewalErrorsCounter(ctx, 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"reason": reason},
		})
		if ctx.Err() == nil && !n.isClosed() && n.reportWarn != nil {
			logErr := err
			if forwardRPCErr != nil {
				logErr = forwardRPCErr
			}
			mono, wall := n.clockTimes()
			if shouldLog, consecutive, suppressed := n.reportWarn.Fail(mono, wall, logErr); shouldLog {
				n.log().Warn("cluster: node report / lease renewal failed",
					"node_id", n.cfg.NodeID,
					"reason", reason,
					"min_lease_remaining_ms", n.minPrimaryLeaseRemainingMS(),
					"consecutive_errs", consecutive,
					"suppressed", suppressed,
					"err", logErr,
				)
			}
		}
		return ReportReply{}, err
	}
	n.metrics.recordLeaseRenewal(true, max((n.clock.MonoNow()-reqStartMono).Milliseconds(), 0))
	n.lastReportOKAt.Store(n.clock.NowMS())
	if n.reportWarn != nil {
		if recovered, prevConsec, suppressed := n.reportWarn.Succeed(); recovered {
			n.log().Info("cluster: node report / lease renewal recovered",
				"node_id", n.cfg.NodeID,
				"min_lease_remaining_ms", n.minPrimaryLeaseRemainingMS(),
				"prev_consecutive_errs", prevConsec,
				"suppressed", suppressed,
			)
		}
	}

	var adoptedTable *Table
	n.mu.Lock()
	if reply.Table != nil {
		if _, installed := n.advanceTable(reply.Table, false); installed {
			adoptedTable = reply.Table
		}
	}
	if reply.RaftLeaderNowMS > n.lastLeaderNowMS {
		n.lastLeaderNowMS = reply.RaftLeaderNowMS
	}
	effectiveLeaderNowMS := n.lastLeaderNowMS
	current := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		current = append(current, ms)
	}
	closed := n.closed
	n.mu.Unlock()

	tbl := n.currentTable()
	nodeAllowed := true
	if tbl != nil && tbl.Version > 0 {
		existing, ok := tbl.Node(n.cfg.NodeID)
		if !ok {
			n.registered.Store(false)
			nodeAllowed = false
		} else if existing.Removed {
			nodeAllowed = false
		} else if existing.BootID != "" && existing.BootID != n.cfg.BootID {
			n.registered.Store(false)
			nodeAllowed = false
		}
	}

	n.mu.Lock()
	if !nodeAllowed {
		clear(n.lastShardLeases)
	} else {
		if tbl != nil {
			for sid, cl := range n.lastShardLeases {
				sr, ok := tbl.Shard(sid)
				ms := n.replicas[sid]
				relinquished := ms != nil && ms.replica.HasPlannedTransfer(cl.term)
				if !ok || relinquished || sr.Primary != n.cfg.NodeID || sr.Term != cl.term || (sr.PrimaryBootID != "" && sr.PrimaryBootID != n.cfg.BootID) {
					delete(n.lastShardLeases, sid)
				}
			}
		}
		if reply.LeaseTTL > 0 && len(reply.GrantedShards) > 0 {
			for sid, grantedTerm := range reply.GrantedShards {
				if grantedTerm == 0 {
					continue
				}
				if ms := n.replicas[sid]; ms != nil && ms.replica.HasPlannedTransfer(grantedTerm) {
					delete(n.lastShardLeases, sid)
					continue
				}
				if tbl != nil {
					sr, ok := tbl.Shard(sid)
					if !ok || sr.Primary != n.cfg.NodeID || sr.Term != grantedTerm || (sr.PrimaryBootID != "" && sr.PrimaryBootID != n.cfg.BootID) {
						continue
					}
				}
				prev, hasPrev := n.lastShardLeases[sid]
				if !hasPrev || grantedTerm > prev.term || (grantedTerm == prev.term && reqStartMono+reply.LeaseTTL > prev.reqStart+prev.leaseTTL) {
					n.lastShardLeases[sid] = cachedShardLease{
						term:     grantedTerm,
						reqStart: reqStartMono,
						leaseTTL: reply.LeaseTTL,
					}
				}
			}
		}
	}
	n.mu.Unlock()

	for _, ms := range current {
		r := ms.replica
		if tbl != nil && r.RevokeIfDeposedBy(tbl) {
			// Immediately close, revoke lease, and step down any primary or
			// promoting replica deposed by the latest routing table.
			r.OnReportAckTagged(0, 0, reqStartMono, 0, effectiveLeaderNowMS)
			continue
		}
		var tblEpoch uint64
		if tbl != nil {
			if sr, ok := tbl.Shard(r.ShardID()); ok {
				tblEpoch = sr.Epoch
			}
		}
		var (
			grantedTerm uint64
			shardTTL    time.Duration
		)
		if nodeAllowed && reply.LeaseTTL > 0 {
			if gt, ok := reply.GrantedShards[r.ShardID()]; ok && gt > 0 && !r.HasPlannedTransfer(gt) {
				grantedTerm = gt
				shardTTL = reply.LeaseTTL
			}
		}
		if grantedTerm > 0 {
			r.OnEmptyPeerReport(grantedTerm, reqStartMono, reply.EmptyPeerShards[r.ShardID()])
		}
		r.OnReportAckTagged(grantedTerm, tblEpoch, reqStartMono, shardTTL, effectiveLeaderNowMS)
	}
	if tbl != nil && !closed {
		wakeStartupReclaim := false
		for _, ms := range current {
			if st := ms.mountedStore(); st != nil {
				if st.IsFenced() {
					ms.unfenceReclaimNotified.Store(false)
				} else {
					n.resetFencedTracking(ms)
					if ms.unfenceReclaimNotified.CompareAndSwap(false, true) {
						wakeStartupReclaim = true
					}
				}
			}
			n.checkFollowerStall(ms, tbl)
			if ms.replica.NeedsCatchup() {
				if sr, ok := tbl.Shard(ms.shardID); ok && sr.Primary != "" && sr.Primary != n.cfg.NodeID {
					n.maybeStartCatchup(ms, sr)
				}
			}
		}
		if wakeStartupReclaim {
			n.wakeWALReclaim()
		}
	}

	if adoptedTable != nil {
		n.triggerAsyncReconcile(adoptedTable)
	} else if !closed {
		n.maybeRetryReconcile()
	}
	return reply, nil
}

// ReconcileTable mounts newly assigned shard replicas, updates existing
// replicas (handling leadership promotion, demotion, ISR changes, and RF=1
// auto-sync WAL), starts background catchup for out-of-sync followers,
// and unmounts replicas removed from tbl.
func (n *Node) ReconcileTable(ctx context.Context, tbl *Table) error {
	return n.reconcileTable(ctx, tbl, true)
}

func (n *Node) reconcileTable(ctx context.Context, tbl *Table, allowCatchup bool) error {
	if tbl == nil || (tbl.Version == 0 && n.coord != nil) {
		return nil
	}

	n.reconcileMu.Lock()
	defer n.reconcileMu.Unlock()

	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return ErrReplicaClosed
	}
	if tbl.MinFormatVersion > CurrentFormatVersion {
		n.mu.Unlock()
		return fmt.Errorf("%w: cluster requires format version >= %d, node binary supports %d",
			ErrIncompatibleFormat, tbl.MinFormatVersion, CurrentFormatVersion)
	}
	if tbl.Version > 0 && n.reconciledVer > 0 && tbl.Version < n.reconciledVer {
		n.mu.Unlock()
		return nil
	}
	if curTbl := n.tablePtr.Load(); tbl.Version > 0 && curTbl != nil && curTbl.Version > tbl.Version {
		// Reconcile the freshest known table rather than letting a delayed
		// caller (e.g. an async SendReport goroutine) regress replicas.
		tbl = curTbl
	} else if curTbl == nil || tbl.Version >= curTbl.Version {
		n.advanceTable(tbl, true)
	}
	// a table from before this node joined can discard WAL files needed
	// for recovery.  wait for this process's registration before mounting.
	// after a partial mount, later tables must still revoke old primaries.
	if n.coord != nil && n.reconciledVer == 0 && len(n.replicas) == 0 {
		if row, ok := tbl.Node(n.cfg.NodeID); !ok || row.Removed || row.BootID != n.cfg.BootID {
			n.mu.Unlock()
			return nil
		}
	}
	leaderNowMS := n.lastLeaderNowMS
	existing := make(map[uint32]*mountedShard, len(n.replicas))
	for id, ms := range n.replicas {
		existing[id] = ms
	}
	n.mu.Unlock()

	assigned := tbl.ShardsForNode(n.cfg.NodeID)
	assignedSet := make(map[uint32]ShardRow, len(assigned))
	for _, sr := range assigned {
		assignedSet[sr.ShardID] = sr
	}

	// Unmount replicas no longer assigned to this node, or due for full-disk reopen.
	unmountedAny := false
	for shardID, ms := range existing {
		if _, keep := assignedSet[shardID]; keep {
			if n.closeForQueueReopen(ms) {
				delete(existing, shardID)
				unmountedAny = true
			}
			continue
		}
		n.unmountShard(ms, true)
		unmountedAny = true
	}
	// Clear any full-disk reopen state for shards no longer assigned to this
	// node (including shards already unmounted in failed/reopening states) so
	// an immediate re-assignment before the next diskProbeLoop tick remounts cleanly.
	n.mu.Lock()
	for shardID := range n.queueReopens {
		if _, keep := assignedSet[shardID]; !keep {
			delete(n.queueReopens, shardID)
		}
	}
	n.mu.Unlock()

	// Collect newly assigned shards (assigned is already in deterministic
	// ShardID order) and mount them concurrently with bounded parallelism.
	var toMount []ShardRow
	for _, sr := range assigned {
		if existing[sr.ShardID] == nil && n.takeQueueReopenMount(sr.ShardID) {
			toMount = append(toMount, sr)
		}
	}

	var (
		newlyMounted map[uint32]*mountedShard
		mountErrs    map[uint32]error
	)
	if len(toMount) > 0 {
		var closedDuringMount bool
		newlyMounted, mountErrs, closedDuringMount = n.mountShardsParallel(toMount)
		if closedDuringMount {
			return ErrReplicaClosed
		}
		for sid, ms := range newlyMounted {
			existing[sid] = ms
		}
	}
	if unmountedAny || len(newlyMounted) > 0 {
		n.rebalancePerShardMemoryCaps()
		n.syncRunWALBudgets()
	}

	// Reconcile all assigned shards in deterministic ShardID order.
	var firstErr error
	mountedAny := false
	wakeReport := false
	for _, sr := range assigned {
		if err, failed := mountErrs[sr.ShardID]; failed {
			metrics.IncrStatestoreShardMountErrorsCounter(ctx, 1, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    map[string]any{"shard_kind": shardKindNames[shardKindIndex(sr.Kind)]},
			})
			n.noteQueueReopenFailed(sr.ShardID, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		ms := existing[sr.ShardID]
		if ms == nil {
			continue
		}
		if _, wasNew := newlyMounted[sr.ShardID]; wasNew {
			mountedAny = true
			if leaderNowMS > 0 {
				ms.replica.OnReportAckTagged(0, 0, 0, 0, leaderNowMS)
			}
		}

		// a stuck follower that the controller removed from InSync escalates
		// before ApplyTable runs.  this releases its shared WAL segments now,
		// and ApplyTable cannot clear the fence before the snapshot catchup.
		escalatedAny := false
		if ms.stuckFenced.Load() {
			nowMono := n.clock.MonoNow()
			st := n.assessFencedShard(ms, tbl, nowMono, n.stuckFenceByteCap(), n.stuckFenceTimeCap())
			if st.eligibleForEscalate && st.triggered && n.escalateStuckFencedShardLocked(ms, st) {
				escalatedAny = true
			}
		}

		applyErr := ms.replica.ApplyTable(ctx, tbl)
		if applyErr != nil && firstErr == nil {
			firstErr = applyErr
		}
		if ms.kvGroup != nil {
			if syncErr := ms.kvGroup.SyncPartitionsFromTable(tbl); syncErr != nil && firstErr == nil {
				firstErr = syncErr
			}
		}
		if ms.queueGroup != nil {
			if syncErr := ms.queueGroup.SyncPartitionsFromTable(tbl); syncErr != nil && firstErr == nil {
				firstErr = syncErr
			}
		}
		if st := ms.mountedStore(); st != nil {
			if st.IsFenced() {
				ms.unfenceReclaimNotified.Store(false)
			} else {
				n.resetFencedTracking(ms)
				if ms.unfenceReclaimNotified.CompareAndSwap(false, true) {
					escalatedAny = true
				}
			}
		}
		if escalatedAny {
			n.wakeWALReclaim()
		}

		if sr.Primary == n.cfg.NodeID {
			if ms.lastInSyncInit {
				for _, id := range sr.InSync {
					if !slices.Contains(ms.lastInSync, id) {
						n.metrics.recordISRChange("expand", "reconcile")
					}
				}
				for _, id := range ms.lastInSync {
					if !slices.Contains(sr.InSync, id) {
						n.metrics.recordISRChange("shrink", "reconcile")
					}
				}
			}
			ms.lastInSync = slices.Clone(sr.InSync)
			ms.lastInSyncInit = true
		} else {
			ms.lastInSync = nil
			ms.lastInSyncInit = false
		}

		if sr.Primary == n.cfg.NodeID && (sr.PrimaryBootID == "" || sr.PrimaryBootID == n.cfg.BootID) && !ms.replica.HasPlannedTransfer(sr.Term) {
			// read the lease after ApplyTable.  SendReport deletes a lease that
			// a deposition or a transfer ended while ApplyTable ran.
			n.mu.RLock()
			cl, ok := n.lastShardLeases[sr.ShardID]
			n.mu.RUnlock()
			if ok && cl.term == sr.Term && cl.leaseTTL > 0 {
				ms.replica.OnReportAckTagged(cl.term, sr.Epoch, cl.reqStart, cl.leaseTTL, leaderNowMS)
			}
			if applyErr == nil && !ms.replica.IsOpen() {
				wakeReport = true
			}
		}

		// a follower that needs catchup or is not in InSync starts a background
		// catchup from the current primary.  without it the follower never
		// rejoins InSync.
		if allowCatchup && sr.Primary != "" && sr.Primary != n.cfg.NodeID && (ms.replica.NeedsCatchup() || !slices.Contains(sr.InSync, n.cfg.NodeID)) {
			n.maybeStartCatchup(ms, sr)
		}
	}

	if tbl.Version > 0 && len(tbl.Shards) > 0 {
		n.forgetOrphanWALShards(assignedSet)
	}

	wakeInitialReclaim := false
	if firstErr == nil && tbl.Version > 0 {
		n.mu.Lock()
		if n.reconciledVer == 0 {
			wakeInitialReclaim = true
		}
		if tbl.Version > n.reconciledVer {
			n.reconciledVer = tbl.Version
			n.reconciledVersion.Store(tbl.Version)
		}
		if n.reconcileFailVer <= tbl.Version {
			n.reconcileFailVer = 0
			n.reconcileNextRetryMono = 0
			n.reconcileBackoff = 0
		}
		n.mu.Unlock()
	} else if firstErr != nil && tbl.Version > 0 {
		nowMono := n.clock.MonoNow()
		n.mu.Lock()
		if n.reconcileFailVer != tbl.Version {
			n.reconcileFailVer = tbl.Version
			n.reconcileBackoff = minReconcileRetryBackoff
		} else {
			n.reconcileBackoff = min(max(n.reconcileBackoff*2, minReconcileRetryBackoff), maxReconcileRetryBackoff)
		}
		n.reconcileNextRetryMono = nowMono + n.reconcileBackoff
		n.mu.Unlock()
	}

	if firstErr == nil {
		metrics.IncrStatestoreReconcileCounter(ctx, 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"result": "ok"},
		})
		if n.reconcileWarn != nil {
			if recovered, prevConsec, suppressed := n.reconcileWarn.Succeed(); recovered {
				n.log().Info("cluster: table reconciliation recovered",
					"node_id", n.cfg.NodeID,
					"table_version", tbl.Version,
					"prev_consecutive_errs", prevConsec,
					"suppressed", suppressed,
				)
			}
		}
	} else {
		metrics.IncrStatestoreReconcileCounter(ctx, 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"result": "err"},
		})
		if ctx.Err() == nil && !n.isClosed() && n.reconcileWarn != nil {
			mono, wall := n.clockTimes()
			if shouldLog, consecutive, suppressed := n.reconcileWarn.Fail(mono, wall, firstErr); shouldLog {
				n.log().Warn("cluster: table reconciliation failed",
					"node_id", n.cfg.NodeID,
					"table_version", tbl.Version,
					"consecutive_errs", consecutive,
					"suppressed", suppressed,
					"err", firstErr,
				)
			}
		}
	}

	if wakeInitialReclaim {
		n.wakeWALReclaim()
	}
	if mountedAny || (wakeReport && firstErr == nil) {
		select {
		case n.reportWakeCh <- struct{}{}:
		default:
		}
	}

	return firstErr
}

func (n *Node) mountedRunCount() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	count := 0
	for _, ms := range n.replicas {
		if ms.kind == ShardKindRun && ms.eng != nil {
			count++
		}
	}
	return count
}

func (n *Node) usesPebbleIdem() bool {
	return !n.cfg.InMemory && ((n.cfg.ShardFSFactory == nil && n.cfg.DataDir != "") || n.cfg.IdemPebbleFS != nil)
}

func (n *Node) mountedPebbleIdemCount() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	count := 0
	for _, ms := range n.replicas {
		if ms.idem != nil && ms.idemPebble {
			count++
		}
	}
	return count
}

func (n *Node) validatePebbleIdemShardMount(sr ShardRow, targetIdemCount int) error {
	if err := ValidateIdemPebbleCacheBudget(
		n.cfg.IdemPebbleCacheBytes,
		n.cfg.IdemMinBlockCacheBytes,
		targetIdemCount,
		n.cfg.IdemPebbleMemTableBytes,
	); err != nil {
		return fmt.Errorf("cluster: mount idem shard %d: %w", sr.ShardID, err)
	}
	return nil
}

// rebalancePerShardMemoryCaps dynamically adjusts mounted Run arena, Queue
// arena, Queue finalize pool, Queue ReadyHub, replication Tail, and WAL
// staging/overlay caps whenever shards mount or unmount and node-level budgets
// are configured.
func (n *Node) rebalancePerShardMemoryCaps() {
	hasRunBudget := n.cfg.NodeRunArenaBudgetBytes > 0
	hasQueueBudget := n.cfg.NodeQueueArenaBudgetBytes > 0 && n.cfg.QueueArenaMaxBytes >= 0
	hasFinalizeBudget := n.cfg.NodeQueueFinalizeBudgetBytes > 0 && n.cfg.QueueFinalizePoolMaxBytes >= 0
	hasTailBudget := n.cfg.NodeTailBudgetBytes > 0
	hasStagingBudget := n.cfg.NodeStagingBudgetBytes > 0
	hasReadyHubBudget := n.cfg.QueueReadyHubMaxEntries > 0 || n.cfg.QueueReadyHubMaxEntriesPerL1 > 0
	if !hasRunBudget && !hasQueueBudget && !hasFinalizeBudget && !hasTailBudget && !hasStagingBudget && !hasReadyHubBudget {
		return
	}

	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return
	}
	var (
		runCount, queueCount, kvCount, idemCount int
		runEngines                               []*engine.Engine
		queueShards                              []*QueueShard
		queueGroups                              []*QueueGroup
		kvGroups                                 []*KVGroup
		idemStores                               []*IdemStore
		replicas                                 []*Replica
	)
	for _, ms := range n.replicas {
		if ms == nil {
			continue
		}
		switch ms.kind {
		case ShardKindRun:
			if ms.eng != nil {
				runCount++
				runEngines = append(runEngines, ms.eng)
			}
		case ShardKindQueue:
			if ms.queue != nil {
				queueCount++
				queueShards = append(queueShards, ms.queue)
			} else if ms.queueGroup != nil {
				queueCount++
				queueGroups = append(queueGroups, ms.queueGroup)
			}
		case ShardKindKV:
			if ms.kvGroup != nil {
				kvCount++
				kvGroups = append(kvGroups, ms.kvGroup)
			}
		case ShardKindIdem:
			if ms.idem != nil {
				idemCount++
				idemStores = append(idemStores, ms.idem)
			}
		}
		if ms.replica != nil {
			replicas = append(replicas, ms.replica)
		}
	}
	n.mu.RUnlock()

	totalShards := runCount + queueCount + kvCount + idemCount
	if totalShards == 0 {
		return
	}

	perShardMaxRun := int64(n.cfg.RunArenaBytes)
	if perShardMaxRun <= 0 {
		perShardMaxRun = DefaultPerShardMaxRunArenaBytes
	}
	perShardMaxQueue := n.cfg.QueueArenaMaxBytes
	if perShardMaxQueue <= 0 {
		perShardMaxQueue = DefaultPerShardMaxQueueArenaBytes
	}
	perShardMaxFinalize := n.cfg.QueueFinalizePoolMaxBytes
	if perShardMaxFinalize <= 0 {
		perShardMaxFinalize = DefaultQueueFinalizePoolPerShardBytes
	}

	var runBudget, queueBudget, finalizeBudget, tailBudget, stagingBudget int64
	if hasRunBudget {
		runBudget = n.cfg.NodeRunArenaBudgetBytes
	}
	if hasQueueBudget {
		queueBudget = n.cfg.NodeQueueArenaBudgetBytes
	}
	if hasFinalizeBudget {
		finalizeBudget = n.cfg.NodeQueueFinalizeBudgetBytes
	}
	if hasTailBudget {
		tailBudget = n.cfg.NodeTailBudgetBytes
	}
	if hasStagingBudget {
		stagingBudget = n.cfg.NodeStagingBudgetBytes
	}
	perShardRun, perShardQueue, perShardTail := DerivePerShardMemoryCaps(
		runBudget, queueBudget, tailBudget,
		perShardMaxRun, perShardMaxQueue,
		runCount, queueCount, totalShards,
	)
	perShardFinalize, perShardStaging := DerivePerShardFinalizeAndStagingCaps(
		finalizeBudget, stagingBudget, perShardMaxFinalize,
		queueCount, totalShards,
	)

	if hasRunBudget && perShardRun > 0 {
		n.lastPerShardRunArenaBytes.Store(perShardRun)
		for _, eng := range runEngines {
			eng.SetMaxActiveArenaBytes(perShardRun)
		}
	}
	if hasQueueBudget && perShardQueue > 0 {
		for _, qs := range queueShards {
			qs.SetArenaMaxBytes(perShardQueue)
		}
	}
	if hasFinalizeBudget && perShardFinalize > 0 {
		for _, qs := range queueShards {
			qs.SetFinalizePoolMaxBytes(perShardFinalize)
		}
	}
	if hasReadyHubBudget && queueCount > 0 {
		if n.readyHubBudget != nil {
			// Share QueueReadyHubMaxEntries elastically across mounted queue
			// shards rather than dividing rigidly by queueCount, keeping
			// per-scope and per-L1 limits at their configured fair bounds so
			// one active shard out of many is not throttled to 1/N.
			for _, qs := range queueShards {
				if hub := qs.ReadyHub(); hub != nil {
					n.readyHubBudget.Register(hub)
					hub.SetAllLimits(
						n.cfg.QueueReadyHubMaxEntries,
						n.cfg.QueueReadyHubMaxEntriesPerScope,
						n.cfg.QueueReadyHubMaxEntriesPerL1,
					)
				}
			}
			for _, qg := range queueGroups {
				if hub := qg.ReadyHub(); hub != nil {
					n.readyHubBudget.Register(hub)
					hub.SetAllLimits(
						n.cfg.QueueReadyHubMaxEntries,
						n.cfg.QueueReadyHubMaxEntriesPerScope,
						n.cfg.QueueReadyHubMaxEntriesPerL1,
					)
				}
			}
		} else if n.cfg.QueueReadyHubMaxEntriesPerL1 > 0 {
			perL1Entries := max(1, n.cfg.QueueReadyHubMaxEntriesPerL1/queueCount)
			for _, qs := range queueShards {
				if hub := qs.ReadyHub(); hub != nil {
					hub.SetL1Limit(perL1Entries)
				}
			}
			for _, qg := range queueGroups {
				if hub := qg.ReadyHub(); hub != nil {
					hub.SetL1Limit(perL1Entries)
				}
			}
		}
	}
	if hasTailBudget && perShardTail > 0 {
		for _, rep := range replicas {
			rep.SetTailMaxBytes(perShardTail)
		}
	}
	if hasStagingBudget && perShardStaging > 0 {
		for _, eng := range runEngines {
			eng.SetMaxFollowerStagingBytes(perShardStaging)
		}
		for _, qs := range queueShards {
			qs.SetMaxOverlayBytes(perShardStaging)
		}
		for _, qg := range queueGroups {
			qg.SetMaxOverlayBytes(perShardStaging)
		}
		for _, kv := range kvGroups {
			kv.SetMaxOverlayBytes(perShardStaging)
		}
		for _, idem := range idemStores {
			idem.SetMaxStagingBytes(perShardStaging)
		}
	}
}

func (n *Node) isClosed() bool {
	n.mu.RLock()
	closed := n.closed
	n.mu.RUnlock()
	return closed
}

func (n *Node) validateRunShardMount(sr ShardRow, targetRunCount int) error {
	maxRuns, initialRuns, numSprigs, arenaBytes := n.cfg.effectiveRunSizing()
	if n.cfg.RunIndexBudgetBytes > 0 {
		if _, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); err != nil {
			return fmt.Errorf("cluster: mount run shard %d: %v: %w", sr.ShardID, err, statestore.ErrInvalidArg)
		}
	} else if initialRuns > 0 {
		if _, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); err != nil {
			return fmt.Errorf("cluster: mount run shard %d: %v: %w", sr.ShardID, err, statestore.ErrInvalidArg)
		}
	} else {
		if _, err := engine.EstimateRunIndexBytes(maxRuns, numSprigs); err != nil {
			return fmt.Errorf("cluster: mount run shard %d: %v: %w", sr.ShardID, err, statestore.ErrInvalidArg)
		}
	}
	if err := engine.ValidateArenaBytes(arenaBytes); err != nil {
		return fmt.Errorf("cluster: mount run shard %d: %w", sr.ShardID, err)
	}
	// a mount during a table apply is checked against the full budget only.
	// a node that crosses the soft watermark after a rebalance keeps the shard
	// and sheds new runs, while a rejected mount leaves the shard assigned and
	// unmounted.
	if n.cfg.RunIndexBudgetBytes > 0 {
		if err := validateRunIndexBudget(
			n.cfg.RunIndexBudgetBytes,
			maxRuns,
			initialRuns,
			numSprigs,
			targetRunCount,
			1000,
		); err != nil {
			return fmt.Errorf("cluster: mount run shard %d: %w", sr.ShardID, err)
		}
	}
	return nil
}

type shardMountOutcome struct {
	ms  *mountedShard
	err error
}

// mountShardsParallel validates per-shard memory budgets in deterministic
// ShardID order, opens the eligible shards concurrently using a bounded worker
// pool, and inserts the successfully opened shards into n.replicas in
// deterministic ShardID order. If the node closes while mounting is in flight,
// all newly opened shards are stopped and closed cleanly.
func (n *Node) mountShardsParallel(toMount []ShardRow) (mounted map[uint32]*mountedShard, mountErrs map[uint32]error, closed bool) {
	// Pre-validate sizing and cumulative node budgets in deterministic ShardID
	// order BEFORE creating shard directories or launching concurrent workers
	// so parallel mounts cannot bypass RunIndex or KV cache budget caps.
	existingRun := n.mountedRunCount()
	existingPebbleKV, existingPebbleQueue := n.mountedPebbleCounts()
	existingPebbleIdem := n.mountedPebbleIdemCount()
	usesPebbleKV := n.usesPebbleKV()
	usesPebbleQueue := n.usesPebbleQueue()
	usesPebbleIdem := n.usesPebbleIdem()
	plannedRun := 0
	plannedPebbleKV := 0
	plannedPebbleQueue := 0
	plannedPebbleIdem := 0

	mountErrs = make(map[uint32]error)
	tasks := make([]ShardRow, 0, len(toMount))
	for _, sr := range toMount {
		switch sr.Kind {
		case ShardKindRun:
			if err := n.validateRunShardMount(sr, existingRun+plannedRun+1); err != nil {
				mountErrs[sr.ShardID] = err
				continue
			}
			plannedRun++
		case ShardKindIdem:
			if usesPebbleIdem {
				if err := n.validatePebbleIdemShardMount(sr, existingPebbleIdem+plannedPebbleIdem+1); err != nil {
					mountErrs[sr.ShardID] = err
					continue
				}
				plannedPebbleIdem++
			}
		case ShardKindKV:
			if usesPebbleKV {
				if err := n.validatePebbleKVShardMount(sr, existingPebbleKV+plannedPebbleKV+1, existingPebbleQueue+plannedPebbleQueue); err != nil {
					mountErrs[sr.ShardID] = err
					continue
				}
				plannedPebbleKV++
			}
		case ShardKindQueue:
			if usesPebbleQueue {
				if err := n.validatePebbleQueueShardMount(sr, existingPebbleKV+plannedPebbleKV, existingPebbleQueue+plannedPebbleQueue+1); err != nil {
					mountErrs[sr.ShardID] = err
					continue
				}
				plannedPebbleQueue++
			}
		}
		tasks = append(tasks, sr)
	}

	if len(tasks) == 0 {
		return nil, mountErrs, false
	}

	// reserve the first RunIndex size of each Run shard from n.runIndexBudget
	// before the mount workers start.  without it, a shard whose index grows
	// during recovery can take the bytes that a later shard needs to open.
	// engine.New takes the bytes with WithPreReservedRunIndexBytes, and the
	// rollback release stops only when NewRunIndexWithConfig owns them.
	type preReservedRunIndex struct {
		bytes   int64
		release func()
		disarm  func()
	}
	preReserved := make([]preReservedRunIndex, len(tasks))
	if n.runIndexBudget != nil && plannedRun > 0 {
		maxRuns, initialRuns, numSprigs, _ := n.cfg.effectiveRunSizing()
		if perRunInitBytes, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); err == nil && perRunInitBytes > 0 {
			for i, sr := range tasks {
				if sr.Kind != ShardKindRun {
					continue
				}
				if n.runIndexBudget.Reserve(perRunInitBytes) {
					var handled atomic.Bool
					budget := n.runIndexBudget
					bytes := perRunInitBytes
					preReserved[i] = preReservedRunIndex{
						bytes: bytes,
						release: func() {
							if handled.CompareAndSwap(false, true) {
								budget.Release(bytes)
							}
						},
						disarm: func() {
							handled.Store(true)
						},
					}
				}
			}
		}
	}
	defer func() {
		for _, pr := range preReserved {
			if pr.release != nil {
				pr.release()
			}
		}
	}()

	workers := n.cfg.MountConcurrency
	if workers <= 0 {
		workers = defaultMountConcurrency()
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}

	outcomes := make([]shardMountOutcome, len(tasks))
	runTask := func(idx int) {
		if rel := preReserved[idx].release; rel != nil {
			defer rel()
		}
		if n.isClosed() {
			outcomes[idx] = shardMountOutcome{err: ErrReplicaClosed}
			return
		}
		ms, err := n.openShardForMount(tasks[idx], preReserved[idx].bytes, preReserved[idx].disarm)
		outcomes[idx] = shardMountOutcome{ms: ms, err: err}
	}

	if workers <= 1 {
		for i := range tasks {
			runTask(i)
		}
	} else {
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(tasks) {
						return
					}
					runTask(idx)
				}
			}()
		}
		wg.Wait()
	}

	mounted = make(map[uint32]*mountedShard, len(tasks))
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		for _, out := range outcomes {
			if out.ms != nil {
				out.ms.replica.Stop()
				_ = out.ms.closeStore()
			}
		}
		return nil, nil, true
	}
	for i, sr := range tasks {
		out := outcomes[i]
		if out.err != nil {
			mountErrs[sr.ShardID] = out.err
			continue
		}
		n.replicas[sr.ShardID] = out.ms
		if out.ms.eng != nil {
			if rt := out.ms.eng.Runtime(); rt != nil && (rt.HasPendingReclaim() || rt.AppliedLSN() < rt.CommittedLSN()) {
				n.reclaimDirty.MarkDirty(sr.ShardID)
			}
		} else if out.ms.idem != nil {
			if out.ms.idem.HasPendingReclaim() || out.ms.idem.HasSweepableData() {
				n.reclaimDirty.MarkDirty(sr.ShardID)
			}
		} else {
			n.seedMountedRuntimeDirty(out.ms)
		}
		mounted[sr.ShardID] = out.ms
	}
	if len(mounted) > 0 {
		n.publishReplicasSnapshotLocked()
	}
	n.mu.Unlock()
	return mounted, mountErrs, false
}

// openShardForMount opens the stores and the replica of sr.  the caller
// validates the memory budgets of sr before it calls openShardForMount,
// because openShardFS creates the shard directories on disk.
func (n *Node) openShardForMount(sr ShardRow, preReservedRunBytes int64, disarmPreReserved func()) (*mountedShard, error) {
	if n.walLayout != nil {
		if err := n.walLayout.Bind(sr.ShardID); err != nil {
			return nil, fmt.Errorf("cluster: bind WAL for shard %d: %w", sr.ShardID, err)
		}
	}
	coord := n.WALCoordinatorForShard(sr.ShardID)
	coldFS, _, catchupFS, err := n.openShardFS(sr.ShardID, sr.Kind)
	if err != nil {
		return nil, err
	}

	ms := &mountedShard{
		shardID:     sr.ShardID,
		kind:        sr.Kind,
		catchupFS:   catchupFS,
		catchupWarn: storemetrics.NewWarnLimiter(0),
		maintWarn:   storemetrics.NewWarnLimiter(0),
		topk: topk.NewTracker(topk.TrackerOptions{
			Now:             n.clock.Now(),
			SampleRate:      n.cfg.TopKSampleRate,
			ErrorSampleRate: 1,
		}),
	}

	replMaxInFlightBytes := n.cfg.ReplMaxInFlightBytes
	if replMaxInFlightBytes <= 0 {
		totalShards := 1
		if tbl := n.tablePtr.Load(); tbl != nil && len(tbl.Shards) > 0 {
			totalShards = len(tbl.Shards)
		}
		replMaxInFlightBytes = DefaultPerPeerReplMaxInFlightBytes(totalShards)
	}

	repCfg := ReplicaConfig{
		ShardID:          sr.ShardID,
		Kind:             sr.Kind,
		NodeID:           n.cfg.NodeID,
		BootID:           n.cfg.BootID,
		ClosedTerm:       n.queueReopenClosedTerm(sr.ShardID),
		SelfAddr:         n.cfg.Addr,
		Clock:            n.clock,
		WALCoord:         coord,
		Coordinator:      n.coord,
		ProposeFunc:      n.proposeForward,
		LeaderShrinkFunc: n.forwardLeaderTimeoutShrink,
		Controller:       n.cfg.Controller,
		Transport:        n.transport,
		ResolveAddr:      n.resolveNodeAddrCurrent,
		WakeReport: func() {
			select {
			case n.reportWakeCh <- struct{}{}:
			default:
			}
		},
		OnCatchupUnpin: func() {
			n.onCatchupUnpin(sr.ShardID)
		},
		OnUnfence: func() {
			n.resetFencedTracking(ms)
		},
		MaxInFlightBatches:           n.cfg.ReplMaxInFlightBatches,
		MaxInFlightBulkBatches:       n.cfg.ReplMaxInFlightBulkBatches,
		MaxInFlightBytes:             replMaxInFlightBytes,
		MaxBulkBatchBytes:            n.cfg.ReplMaxBulkBatchBytes,
		BulkCoalesceRecordBytes:      n.cfg.ReplBulkCoalesceRecordBytes,
		PipelineMinControlBatchBytes: n.cfg.ReplPipelineMinControlBatchBytes,
		ReplNodeByteBudget:           n.replByteBudget,
		AckTimeout:                   n.cfg.AckTimeout,
		TimeoutEvictAfter:            n.cfg.TimeoutEvictAfter,
		SlowFollowerThresholdUS:      n.cfg.SlowFollowerThresholdUS,
		SlowFollowerDuration:         n.cfg.SlowFollowerDuration,
		CatchupFlushBytesPerSec:      n.cfg.CatchupFlushBytesPerSec,
		CatchupLimiter:               n.catchupLimiter,
		CatchupSem:                   n.nonRunCatchupSem,
		CatchupFSFactory: func() (sys.FileStore, error) {
			return catchupFS, nil
		},
		OnReemitIdemTombstone: n.onReemitIdemTombstone,
		TraceSink:             n.cfg.TraceSink,
		Logger:                n.logger,
		metrics:               &n.metrics,
	}

	switch sr.Kind {
	case ShardKindRun:
		repCfg.CatchupSem = n.runCatchupSem
		reclaimer := NewDeferredReclaimer()
		opts := make([]engine.Option, 0, len(n.cfg.EngineOpts)+18)
		nodeID := n.cfg.NodeID
		shardID := sr.ShardID
		maintWarn := ms.maintWarn
		maintErrHandler := func(err error) {
			stage := "unknown"
			var me *engine.MaintenanceError
			if errors.As(err, &me) && me.Stage != "" {
				stage = me.Stage
			}
			metrics.IncrStatestoreRunMaintenanceErrorsCounter(context.Background(), 1, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    map[string]any{"stage": stage},
			})
			mono, wall := n.clockTimes()
			if shouldLog, consecutive, suppressed := maintWarn.Fail(mono, wall, err); shouldLog {
				n.log().Warn("cluster: run engine maintenance error",
					"node_id", nodeID,
					"shard_id", shardID,
					"stage", stage,
					"consecutive_errs", consecutive,
					"suppressed", suppressed,
					"err", err,
				)
			}
		}
		if (coldFS != nil || coord != nil) && n.cfg.RunMaintInterval == 0 {
			opts = append(opts,
				engine.WithBackgroundMaintenance(DefaultRunMaintInterval),
				engine.WithMaintenanceErrorHandler(maintErrHandler),
			)
		}
		// Apply EngineOpts first so explicit NodeConfig.Run* overrides and
		// node-owned invariants take precedence consistently with validation.
		opts = append(opts, n.cfg.EngineOpts...)
		if n.cfg.RunMaxRuns > 0 {
			opts = append(opts, engine.WithMaxRuns(n.cfg.RunMaxRuns))
		}
		if n.cfg.RunIndexSprigs > 0 {
			opts = append(opts, engine.WithNumSprigs(n.cfg.RunIndexSprigs))
		}
		if n.cfg.RunArenaBytes > 0 {
			opts = append(opts, engine.WithArenaBytes(n.cfg.RunArenaBytes))
		}
		if n.cfg.RunFlushAge > 0 {
			opts = append(opts, engine.WithFlushAge(n.cfg.RunFlushAge))
		}
		if n.cfg.RunHighWaterMark > 0 {
			opts = append(opts, engine.WithHighWaterMark(n.cfg.RunHighWaterMark))
		}
		if n.cfg.RunMaintInterval < 0 {
			opts = append(opts, engine.WithBackgroundMaintenance(0))
		} else if (coldFS != nil || coord != nil) && n.cfg.RunMaintInterval > 0 {
			opts = append(opts,
				engine.WithBackgroundMaintenance(n.cfg.RunMaintInterval),
				engine.WithMaintenanceErrorHandler(maintErrHandler),
			)
		}
		opts = append(opts,
			engine.WithClock(n.clock),
			engine.WithLogger(n.logger),
			engine.WithShardID(sr.ShardID),
			engine.WithDirtySet(&n.runtimeDirty),
			engine.WithReclaimHookWithLSN(reclaimer.Hook),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithKeyTTL(n.cfg.KeyTTL),
		)
		if n.runIndexBudget != nil {
			opts = append(opts, engine.WithRunIndexBudget(n.runIndexBudget))
			if preReservedRunBytes > 0 {
				opts = append(opts, engine.WithPreReservedRunIndexBytes(preReservedRunBytes, disarmPreReserved))
			}
		}
		if coord != nil {
			opts = append(opts,
				engine.WithSharedWAL(coord),
				engine.WithOnWALCheckpointAdvance(n.onRunCheckpointAdvance),
			)
		}
		var runKeepFS sys.FileStore
		if coldFS != nil {
			opts = append(opts, engine.WithColdStore(coldFS, cold.WithSyncIO(true)))
			if n.cfg.DataDir != "" {
				runKeepDir := filepath.Join(n.cfg.DataDir, fmt.Sprintf("run-%d.keep", sr.ShardID))
				if runKeepFS, err = sys.NewOSFileStore(runKeepDir); err != nil {
					return nil, fmt.Errorf("cluster: open run keep dir for shard %d: %w", sr.ShardID, err)
				}
				if err := syncOSDir(n.cfg.DataDir); err != nil {
					return nil, fmt.Errorf("cluster: sync data dir for run keep shard %d: %w", sr.ShardID, err)
				}
			} else {
				runKeepFS = sim.NewSimFS(sim.NewRand(uint64(sr.ShardID) + 1))
			}
			opts = append(opts, engine.WithKeepFS(runKeepFS))
		}

		eng, err := engine.New(opts...)
		if err != nil {
			return nil, fmt.Errorf("cluster: open engine shard %d: %w", sr.ShardID, err)
		}
		if coord != nil && !eng.HasCustomWALCheckpointBudget() {
			eng.SetWALCheckpointBudget(n.stripeCheckpointBudget())
		}
		ms.eng = eng
		ms.store = eng
		ms.snap = runEngineSnapshot{Engine: eng}
		ms.reclaimer = reclaimer
		repCfg.Engine = eng
		repCfg.DeferredReclaimer = reclaimer

	case ShardKindIdem:
		idemCfg := IdemStoreConfig{
			ShardID:        sr.ShardID,
			Clock:          n.clock,
			Logger:         n.logger,
			WALCoord:       coord,
			DirtySet:       &n.runtimeDirty,
			SnapFS:         coldFS,
			DefaultTTL:     n.cfg.KeyTTL,
			CommitTracking: true,
			StartFenced:    true,
		}
		isPebbleIdem := false
		if n.usesPebbleIdem() {
			if n.cfg.DataDir != "" {
				idemCfg.PebbleDir = filepath.Join(n.cfg.DataDir, fmt.Sprintf("shard-%d", sr.ShardID), "idem")
				if idemCfg.KeepFS, err = sys.NewOSFileStore(idemCfg.PebbleDir + ".keep"); err != nil {
					return nil, fmt.Errorf("cluster: open idem keep dir for shard %d: %w", sr.ShardID, err)
				}
			} else {
				idemCfg.PebbleDir = fmt.Sprintf("shard-%d/idem", sr.ShardID)
				idemCfg.KeepFS = sim.NewSimFS(sim.NewRand(uint64(sr.ShardID) + 1))
			}
			idemCfg.PebbleSharedCache = n.getOrCreateIdemCache()
			idemCfg.PebbleCompactions = n.pebbleCompactions
			idemCfg.PebbleCacheBytes = n.cfg.IdemPebbleCacheBytes
			idemCfg.PebbleMemTableBytes = n.cfg.IdemPebbleMemTableBytes
			idemCfg.PebbleFS = n.cfg.IdemPebbleFS
			idemCfg.SnapFS = nil
			isPebbleIdem = true
		}
		idem, err := NewIdemStore(idemCfg)
		if err != nil {
			return nil, fmt.Errorf("cluster: open idem store shard %d: %w", sr.ShardID, err)
		}
		ms.idem = idem
		ms.idemPebble = isPebbleIdem
		ms.store = idem
		ms.snap = idem.FileSnapshotStore()
		repCfg.IdemStore = idem

	case ShardKindKV:
		if err := n.mountKVShard(sr, coldFS, ms, &repCfg, true); err != nil {
			return nil, err
		}

	case ShardKindQueue:
		if err := n.mountQueueShard(sr, coldFS, ms, &repCfg, true); err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("%w: unknown shard kind %d for shard %d", ErrInvalidCommand, sr.Kind, sr.ShardID)
	}

	rep, err := NewReplica(repCfg)
	if err != nil {
		_ = ms.closeStore()
		return nil, fmt.Errorf("cluster: create replica shard %d: %w", sr.ShardID, err)
	}
	// Pre-latch empty-disk catchup before mountShardsParallel publishes this
	// ModeInit replica to n.replicasSnap, closing the window where an in-flight
	// primary batch arrives prior to ApplyTable and records a false lsn_gap.
	if sr.MinCommittedTerm > 0 {
		if walTerm, walLSN, _ := rep.durableWALState(); walTerm == 0 && walLSN == 0 {
			rep.follower.SetEmptyDiskNeedsCatchup()
		}
	}
	if coord != nil {
		coord.SetShardAutoSync(sr.ShardID, len(sr.InSync) <= 1)
	}
	if tail := rep.Tail(); tail != nil {
		tail.SetShardMeta(sr.ShardID, sr.Kind)
	}
	ms.replica = rep
	ms.checkPrimaryWriteFn = rep.CheckPrimaryWrite
	return ms, nil
}

func (n *Node) unmountShard(ms *mountedShard, forgetWAL bool) {
	coord := n.WALCoordinatorForShard(ms.shardID)
	n.mu.Lock()
	delete(n.replicas, ms.shardID)
	delete(n.nonRuntimeShards, ms.shardID)
	if forgetWAL {
		delete(n.queueReopens, ms.shardID)
	}
	n.publishReplicasSnapshotLocked()
	n.mu.Unlock()
	n.runtimeDirty.Remove(ms.shardID)
	n.reclaimDirty.Remove(ms.shardID)
	n.walUnpinnedShards.Remove(ms.shardID)
	n.commitDirty.Remove(ms.shardID)
	n.sweepDirty.Remove(ms.shardID)
	n.queueLeaderDirty.Remove(ms.shardID)
	n.queueMaintDirty.Remove(ms.shardID)
	if ms.queue != nil || ms.queueGroup != nil {
		if n.readyHubBudget != nil {
			if ms.queue != nil {
				if hub := ms.queue.ReadyHub(); hub != nil {
					n.readyHubBudget.Unregister(hub)
				}
			} else if ms.queueGroup != nil {
				if hub := ms.queueGroup.ReadyHub(); hub != nil {
					n.readyHubBudget.Unregister(hub)
				}
			}
		}
		if n.queueWakeHub != nil {
			n.queueWakeHub.NotifyTopologyChange(ms.shardID)
		}
		if pool := n.queueRotateProbe.Load(); pool != nil {
			pool.DropShard(ms.shardID)
		}
	}

	ms.catchupMu.Lock()
	if ms.catchupCancel != nil {
		ms.catchupCancel()
		ms.catchupCancel = nil
	}
	ms.catchupMu.Unlock()
	ms.catchupWG.Wait()

	ms.replica.Stop()
	if rt := ms.replica.storeRuntime(); rt != nil && rt.KeptData() != nil {
		// These files can be the only surviving copy after all replicas failed;
		// the shared WAL already forgot the shard when its records were copied.
		forgetWAL = false
	}
	snap := ms.snapshotStore()
	if forgetWAL && snap != nil {
		// On an error the files stay as they are and the shard is not
		// forgotten. If the wipe wrote its install marker, the next start of
		// the shard discards local files and catches up.
		if err := snap.WipeForInstall(); err != nil {
			n.log().Warn("cluster: unmount shard wipe failed",
				"node_id", n.cfg.NodeID,
				"shard_id", ms.shardID,
				"err", err,
			)
			_ = ms.closeStore()
			return
		}
	}
	if ms.idem == nil {
		_ = ms.closeStore()
	}
	if forgetWAL && coord != nil {
		if w := coord.WAL(); w != nil {
			// The RecShardReset must be durable before idem.snap is removed.
			// If idem.snap goes first, a restart replays only the WAL tail and
			// loses the keys in idem.snap. On an error the files stay as they
			// are and the shard is not forgotten.
			if err := w.AppendShardReset(ms.shardID, 0, 0, 0); err != nil {
				n.log().Warn("cluster: unmount shard wal reset failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", err,
				)
				if ms.idem != nil {
					_ = ms.idem.Close()
				}
				return
			}
		}
	}
	if ms.idem != nil {
		if forgetWAL {
			_ = ms.idem.wipeDiskSnapshot(false)
		}
		_ = ms.idem.Close()
	}
	if forgetWAL && coord != nil {
		coord.ForgetShard(ms.shardID)
	}
}

// forgetOrphanWALShards marks any WAL shard that is neither assigned to this
// node in the latest routing table nor currently mounted as forgotten so
// shards removed while this node was down (or after an unmount failure) do not
// pin sealed shared-WAL segments forever.
func (n *Node) forgetOrphanWALShards(assignedSet map[uint32]ShardRow) {
	for _, coord := range n.walCoordinators() {
		w := coord.WAL()
		if w == nil {
			continue
		}
		for shardID := range w.AllShardStates() {
			if _, assigned := assignedSet[shardID]; assigned {
				continue
			}
			n.mu.RLock()
			closed := n.closed
			_, mounted := n.replicas[shardID]
			n.mu.RUnlock()
			if closed {
				return
			}
			if mounted || w.IsShardForgotten(shardID) {
				continue
			}
			coord.ForgetShard(shardID)
			if !w.IsShardForgotten(shardID) {
				n.log().Warn("cluster: failed to forget orphan wal shard",
					"node_id", n.cfg.NodeID,
					"shard_id", shardID,
					"wal_halt_err", w.HaltErr(),
				)
			}
		}
	}
}

func syncOSDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func (n *Node) openShardFS(shardID uint32, kind ShardKind) (coldFS, auxFS, catchupFS sys.FileStore, err error) {
	switch kind {
	case ShardKindRun, ShardKindIdem, ShardKindKV, ShardKindQueue:
	default:
		return nil, nil, nil, fmt.Errorf("%w: unknown shard kind %d for shard %d", ErrInvalidCommand, kind, shardID)
	}
	if n.cfg.ShardFSFactory != nil {
		return n.cfg.ShardFSFactory(shardID, kind)
	}
	if n.cfg.InMemory && n.cfg.DataDir == "" {
		return nil, nil, nil, nil
	}
	if n.cfg.DataDir == "" {
		if kind == ShardKindIdem && n.cfg.IdemPebbleFS != nil {
			return nil, nil, nil, nil
		}
		if kind == ShardKindKV && n.cfg.KVPebbleFS != nil {
			return nil, nil, nil, nil
		}
		if kind == ShardKindQueue && n.cfg.QueueV2 && n.cfg.QueuePebbleFS != nil {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, fmt.Errorf("cluster: NodeConfig requires ShardFSFactory or DataDir for shard %d", shardID)
	}
	base := filepath.Join(n.cfg.DataDir, fmt.Sprintf("shard-%d", shardID))
	catchupFS, err = sys.NewOSFileStore(filepath.Join(base, "catchup"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cluster: open catchup dir for shard %d: %w", shardID, err)
	}
	switch kind {
	case ShardKindRun:
		coldFS, err = sys.NewOSFileStore(filepath.Join(base, "cold"))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cluster: open cold dir for shard %d: %w", shardID, err)
		}
	case ShardKindIdem:
		coldFS, err = sys.NewOSFileStore(filepath.Join(base, "idem"))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cluster: open idem dir for shard %d: %w", shardID, err)
		}
	case ShardKindKV:
		coldFS, err = sys.NewOSFileStore(filepath.Join(base, "kv"))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cluster: open kv dir for shard %d: %w", shardID, err)
		}
	case ShardKindQueue:
		coldFS, err = sys.NewOSFileStore(filepath.Join(base, "queue"))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cluster: open queue dir for shard %d: %w", shardID, err)
		}
		auxFS, err = sys.NewOSFileStore(filepath.Join(base, "queue-idx"))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cluster: open queue-idx dir for shard %d: %w", shardID, err)
		}
	default:
		return nil, nil, nil, fmt.Errorf("%w: unknown shard kind %d for shard %d", ErrInvalidCommand, kind, shardID)
	}
	// Sync shard-<id> and DataDir so newly created shard directories survive a
	// power loss once WAL metadata is durable.
	if err := syncOSDir(base); err != nil {
		return nil, nil, nil, fmt.Errorf("cluster: sync shard dir for shard %d: %w", shardID, err)
	}
	if err := syncOSDir(n.cfg.DataDir); err != nil {
		return nil, nil, nil, fmt.Errorf("cluster: sync data dir for shard %d: %w", shardID, err)
	}
	return coldFS, auxFS, catchupFS, nil
}

// checkFollowerStall sets the LSN-gap latch of a follower whose durable LSN
// does not move for SlowFollowerDuration while the commit point that its
// primary sends moves past it more than once.  the follower then runs a delta
// catchup when the shared WAL still has the records.  the commit point comes
// only from batches and heartbeats, and a primary sends a heartbeat to a peer
// outside InSync and Expanding only when the next record of that peer left the
// primary Tail.  so the check covers a live primary that can no longer feed
// such a peer and whose batch with the LSN gap does not arrive.
func (n *Node) checkFollowerStall(ms *mountedShard, tbl *Table) {
	r := ms.replica
	sr, ok := tbl.Shard(ms.shardID)
	now := n.clock.MonoNow()
	bound := n.cfg.SlowFollowerDuration
	if bound <= 0 {
		bound = DefaultSlowFollowerDuration
	}
	// catchupMu covers the reads, the decision and the latch.  a catchup starts
	// and ends under catchupMu, so it cannot start or end between them, and the
	// reads see the durable LSN of a catchup that ended before the lock.  the
	// reads and the latch are lock-free and do not wait on a WAL fsync.
	ms.catchupMu.Lock()
	defer ms.catchupMu.Unlock()
	_, durable, _, _, _, _ := r.follower.ReportStats()
	committed := r.follower.LeaderCommittedLSN()
	switch {
	case !ok || sr.Primary == "" || sr.Primary == n.cfg.NodeID || ms.catchingUp || r.Mode() != ModeFollower ||
		durable != ms.stallDurable || committed <= durable:
		ms.stallDurable = durable
		ms.stallCommitted = committed
		ms.stallSince = now
	case ms.stallCommitted <= durable:
		// the first commit point above the durable LSN.  the follower does not
		// start a catchup for a primary that stops after it sent this commit
		// point.
		ms.stallCommitted = committed
	case committed > ms.stallCommitted && now-ms.stallSince >= bound:
		ms.stallCommitted = committed
		ms.stallSince = now
		r.follower.MarkStalled()
	}
}

func (n *Node) maybeStartCatchup(ms *mountedShard, row ShardRow) {
	if ms.catchupFS == nil || n.transport == nil {
		return
	}
	n.mu.Lock()
	if n.closed || n.replicas[ms.shardID] != ms {
		n.mu.Unlock()
		return
	}
	ms.catchupMu.Lock()
	// a catchup that completed at this term leaves the follower streaming
	// from the primary of this term.  a later epoch alone, from BeginExpand
	// or from the confirm of an aborted transfer, does not stop that stream,
	// and a new catchup refuses batches while a quorum waits for this node.
	// a follower outside InSync and Expanding still restarts on a new epoch,
	// because a primary that replaces its replicator forgets a follower that
	// waits for BeginExpand.
	inQuorum := slices.Contains(row.InSync, n.cfg.NodeID) || slices.Contains(row.Expanding, n.cfg.NodeID)
	caughtUp := ms.catchupDoneTerm == row.Term && (inQuorum || ms.catchupDoneEpoch == row.Epoch)
	if ms.catchingUp || (caughtUp && !ms.replica.NeedsCatchup()) {
		ms.catchupMu.Unlock()
		n.mu.Unlock()
		return
	}
	catchupCtx, cancel := context.WithCancel(n.nodeCtx)
	ms.catchingUp = true
	ms.catchupCancel = cancel
	ms.catchupWG.Add(1)
	n.bgWG.Add(1)
	ms.catchupMu.Unlock()
	n.mu.Unlock()

	go func() {
		defer n.bgWG.Done()
		defer ms.catchupWG.Done()
		defer func() {
			ms.catchupMu.Lock()
			ms.catchingUp = false
			ms.catchupCancel = nil
			ms.catchupMu.Unlock()
			cancel()
		}()

		backoff := defaultCatchupInitialBackoff
		kindName := shardKindNames[shardKindIndex(ms.kind)]
		for {
			if catchupCtx.Err() != nil {
				return
			}
			tbl := n.currentTable()
			if tbl == nil {
				return
			}
			sr, ok := tbl.Shard(ms.shardID)
			needsCatchup := ms.replica.NeedsCatchup()
			if !ok || !slices.Contains(sr.Replicas, n.cfg.NodeID) || sr.Primary == n.cfg.NodeID || (!needsCatchup && slices.Contains(sr.InSync, n.cfg.NodeID)) {
				return
			}
			if sr.Primary == "" {
				delay := jitteredCatchupRetryBackoff(n.clock, backoff)
				if err := sleepClock(catchupCtx, n.clock, delay); err != nil {
					return
				}
				backoff = min(backoff*2, defaultCatchupMaxBackoff)
				continue
			}

			primaryAddr := n.resolveNodeAddr(tbl, sr.Primary)
			err := ms.replica.RunCatchup(catchupCtx, primaryAddr, ms.catchupFS)
			if err == nil {
				n.resetFencedTracking(ms)
				ms.catchupMu.Lock()
				ms.catchupDoneEpoch = sr.Epoch
				ms.catchupDoneTerm = sr.Term
				ms.catchupMu.Unlock()
				if ms.catchupWarn != nil {
					if recovered, prevConsec, suppressed := ms.catchupWarn.Succeed(); recovered {
						n.log().Info("cluster: shard catchup recovered",
							"node_id", n.cfg.NodeID,
							"shard_id", ms.shardID,
							"shard_kind", kindName,
							"attempts", ms.catchupAttempts.Load(),
							"prev_consecutive_errs", prevConsec,
							"suppressed", suppressed,
						)
					}
				}
				// Immediately wake the heartbeat reporter so the coordinator
				// observes the post-catchup follower role instead of a stale
				// catchup report.
				select {
				case n.reportWakeCh <- struct{}{}:
				default:
				}
				return
			}
			if catchupCtx.Err() != nil {
				return
			}
			ms.recordCatchupFailure()
			attempt := ms.catchupAttempts.Add(1)
			metrics.IncrStatestoreCatchupRetriesCounter(catchupCtx, 1, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    map[string]any{"shard_kind": kindName},
			})
			delay := jitteredCatchupRetryBackoff(n.clock, backoff)
			if ms.catchupWarn != nil {
				mono, wall := n.clockTimes()
				if shouldLog, consecutive, suppressed := ms.catchupWarn.Fail(mono, wall, err); shouldLog {
					n.log().Warn("cluster: shard catchup failed, retrying",
						"node_id", n.cfg.NodeID,
						"shard_id", ms.shardID,
						"shard_kind", kindName,
						"attempt", attempt,
						"consecutive_errs", consecutive,
						"suppressed", suppressed,
						"backoff", delay,
						"err", err,
					)
				}
			}
			if err := sleepClock(catchupCtx, n.clock, delay); err != nil {
				return
			}
			backoff = min(backoff*2, defaultCatchupMaxBackoff)
		}
	}()
}

// RestartCheckpointResult counts shards at the start of the pass.  a shard
// is covered when wal.ckpt lets recovery skip its entire applied prefix.
type RestartCheckpointResult struct {
	Shards  int `json:"shards"`
	Covered int `json:"covered"`
	Skipped int `json:"skipped"`
	Pending int `json:"pending"`
	Failed  int `json:"failed"`
}

// PrepareForRestart checkpoints mounted shards while replication continues.
// writes after the captured targets stay in the WAL for recovery.
func (n *Node) PrepareForRestart(ctx context.Context) (RestartCheckpointResult, error) {
	var result RestartCheckpointResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !n.preparingRestart.CompareAndSwap(false, true) {
		return result, errors.New("cluster: restart checkpoint already in progress")
	}
	defer n.preparingRestart.Store(false)
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return result, ErrReplicaClosed
	}
	snap := n.replicasSnap.Load()
	n.bgWG.Add(1)
	n.mu.Unlock()
	defer n.bgWG.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(n.nodeCtx, cancel)
	defer stop()

	result.Shards = len(*snap)
	if len(n.walCoords) <= 1 && n.WALHalted() {
		result.Skipped = result.Shards
		return result, wal.ErrWALHalted
	}
	if n.walCoord == nil || n.walCoord.WAL() == nil || n.walCoord.DiskFull() {
		result.Skipped = result.Shards
		return result, nil
	}

	type checkpoint struct {
		ms     *mountedShard
		rt     *shard.Runtime
		store  contextReclaimableStore
		target uint64
		lag    uint64
		err    error
	}
	work := make([]checkpoint, 0, result.Shards)
	var errs []error
	for _, ms := range *snap {
		if n.shardWAL(ms.shardID).Halted() {
			result.Skipped++
			errs = append(errs, fmt.Errorf("checkpoint shard %d: %w", ms.shardID, wal.ErrWALHalted))
			continue
		}
		store, ok := ms.mountedStore().(interface {
			runtimeProviderStore
			contextReclaimableStore
		})
		if !ok || store.Runtime() == nil {
			result.Skipped++
			continue
		}
		rt := store.Runtime()
		if rt.Closed() || rt.Fenced() || rt.Installing() || rt.NeedsCatchup() || rt.UnhealthyError() != nil {
			result.Skipped++
			continue
		}
		target := rt.AppliedLSN()
		if target == 0 || rt.WALCheckpoint() > target {
			result.Covered++
			continue
		}
		lag := target - min(target, rt.CheckpointLSN())
		work = append(work, checkpoint{ms: ms, rt: rt, store: store, target: target, lag: lag})
	}
	slices.SortFunc(work, func(a, b checkpoint) int {
		return cmp.Compare(b.lag, a.lag)
	})

	// limit disk traffic while the node still serves writes.  each worker
	// owns its result until both workers finish.
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(2, len(work)) {
		wg.Go(func() {
			for ctx.Err() == nil && !n.DiskFull() {
				i := int(next.Add(1)) - 1
				if i >= len(work) {
					return
				}
				job := &work[i]
				if n.shardWAL(job.ms.shardID).Halted() {
					job.err = wal.ErrWALHalted
					continue
				}
				if n.mountedShardFast(job.ms.shardID) != job.ms || job.rt.Fenced() || job.rt.NeedsCatchup() {
					continue
				}
				if job.ms.eng != nil {
					// leave time to publish the completed runs and visit
					// other shards when one shard has a large backlog.
					flushCtx, stopFlush := withClockTimeout(ctx, n.clock, time.Second)
					job.err = job.ms.eng.FlushForRestart(flushCtx, job.target)
					if errors.Is(job.err, context.Canceled) && errors.Is(context.Cause(flushCtx), context.DeadlineExceeded) && ctx.Err() == nil {
						job.err = nil
					}
					stopFlush()
				}
				if job.err == nil {
					job.err = n.reclaimShardWAL(ctx, job.store)
				}
			}
		})
	}
	wg.Wait()

	// a deadline can leave completed checkpoints in memory.  save their
	// guarded floors in wal.ckpt unless shutdown was cut short.
	if len(work) > 0 && !errors.Is(ctx.Err(), context.Canceled) {
		for i, coord := range n.walCoordinators() {
			if coord.WAL().Halted() {
				continue
			}
			if err := coord.PersistCheckpoints(); err != nil {
				errs = append(errs, fmt.Errorf("persist wal.ckpt stripe %d: %w", i, err))
			}
		}
	}
	for _, job := range work {
		if job.err != nil {
			result.Failed++
			errs = append(errs, fmt.Errorf("checkpoint shard %d: %w", job.ms.shardID, job.err))
		} else if n.mountedShardFast(job.ms.shardID) == job.ms && job.rt.WALCheckpoint() > job.target {
			result.Covered++
		} else {
			result.Pending++
		}
	}
	return result, errors.Join(append(errs, ctx.Err())...)
}

// Close stops background loops, unmounts all replicas cleanly, closes all
// shard engines and idempotency stores, and closes the shared node WAL.
func (n *Node) Close() error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		replicas = append(replicas, ms)
	}
	clear(n.replicas)
	n.publishReplicasSnapshotLocked()
	n.mu.Unlock()

	if n.queueWakeHub != nil {
		n.queueWakeHub.Close()
	}
	if pool := n.queueRotateProbe.Load(); pool != nil {
		pool.Close()
	}
	n.nodeCancel()
	for _, ms := range replicas {
		ms.catchupMu.Lock()
		if ms.catchupCancel != nil {
			ms.catchupCancel()
			ms.catchupCancel = nil
		}
		ms.catchupMu.Unlock()
	}
	n.bgWG.Wait()

	// a ReconcileTable call from outside the background goroutines can still
	// mount or unmount a shard with the node WAL.  it must finish before the
	// shards and the WAL close.
	n.reconcileMu.Lock()
	defer n.reconcileMu.Unlock()

	var firstErr error
	for _, ms := range replicas {
		ms.replica.Stop()
		if err := ms.closeStore(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if n.readyHubBudget != nil {
		n.readyHubBudget.Close()
	}
	if err := n.closeKVPool(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := n.closeQueuePool(); err != nil && firstErr == nil {
		firstErr = err
	}
	n.closeKVCache()
	n.closeIdemCache()
	if n.walLayout != nil {
		if err := n.walLayout.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	} else if n.walCoord != nil {
		if err := n.walCoord.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// advanceTable atomically advances n.tablePtr to tbl when tbl has a higher
// version than the current table (or equal version when allowEqual is true).
func (n *Node) advanceTable(tbl *Table, allowEqual bool) (*Table, bool) {
	if tbl == nil {
		return n.tablePtr.Load(), false
	}
	for {
		cur := n.tablePtr.Load()
		if cur != nil {
			if tbl.Version < cur.Version || (!allowEqual && tbl.Version == cur.Version) {
				return cur, false
			}
		}
		if n.tablePtr.CompareAndSwap(cur, tbl) {
			n.noteRecoveredIdemShards(cur, tbl)
			return tbl, true
		}
	}
}

func (n *Node) currentTable() *Table {
	cur := n.tablePtr.Load()
	if n.coord == nil {
		return cur
	}
	coordTbl := n.coord.Table()
	if coordTbl != nil && coordTbl.Version > 0 && (cur == nil || coordTbl.Version > cur.Version) {
		cur, _ = n.advanceTable(coordTbl, false)
	}
	if cur == nil {
		return coordTbl
	}
	return cur
}

func (n *Node) resolveNodeAddrCurrent(nodeID string) string {
	return n.resolveNodeAddr(n.currentTable(), nodeID)
}

func (n *Node) resolveNodeAddr(tbl *Table, nodeID string) string {
	if addr := tbl.nodeAddr(nodeID); addr != "" {
		return addr
	}
	if nodeID == n.cfg.NodeID && n.cfg.Addr != "" {
		return n.cfg.Addr
	}
	return nodeID
}

// HandleRPC dispatches all inbound wire frames across the five protocol
// namespaces: replication/catchup (1..31), client state operations (32..63 and
// 128..191), coordinator control-plane operations (64..95), live admin
// controls (96..127), and internal partition migration RPCs (192..209).
func (n *Node) HandleRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, _, _, err := n.handleRPCPooled(ctx, msgID, payload, false)
	return respID, respBytes, err
}

// HandleRPCPooled dispatches an inbound RPC like HandleRPC and, for hot
// response paths, encodes the response into a pooled binWriter buffer returned
// alongside releaseBinBuf. Callers MUST invoke release(respBuf) after finishing
// with respPayload (e.g. via tcp.Transport.ListenPooled).
func (n *Node) HandleRPCPooled(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, *[]byte, func(*[]byte), error) {
	return n.handleRPCPooled(ctx, msgID, payload, true)
}

func (n *Node) handleRPCPooled(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, *[]byte, func(*[]byte), error) {
	switch {
	case msgID >= 1 && msgID <= 31:
		respID, respBytes, respBP, err := n.handleReplRPC(ctx, msgID, payload, poolResp)
		if respBP != nil {
			return respID, respBytes, respBP, releaseBinBuf, err
		}
		return respID, respBytes, nil, nil, err
	case IsClientMessageID(msgID):
		respID, respBytes, respBP, err := n.handleClientRPC(ctx, msgID, payload, poolResp)
		if respBP != nil {
			return respID, respBytes, respBP, releaseBinBuf, err
		}
		return respID, respBytes, nil, nil, err
	case msgID >= 64 && msgID <= 95:
		respID, respBytes, err := n.handleCoordinatorRPC(ctx, msgID, payload)
		return respID, respBytes, nil, nil, err
	case msgID >= 96 && msgID <= 127:
		respID, respBytes, err := n.handleAdminRPC(ctx, msgID, payload)
		return respID, respBytes, nil, nil, err
	case IsPartitionMigrationMessageID(msgID):
		respID, respBytes, err := n.handlePartitionMigrationMessage(ctx, msgID, payload)
		return respID, respBytes, nil, nil, err
	default:
		return 0, nil, nil, nil, fmt.Errorf("%w: unsupported msgID %d", ErrInvalidMessage, msgID)
	}
}

// --- Replication & Catchup RPC Dispatch (1..31) ---

func (n *Node) handleReplRPC(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, *[]byte, error) {
	if msgID == MsgPartSnapStageReq {
		respID, respBytes, err := n.handlePartSnapStageFollower(ctx, payload)
		return respID, respBytes, nil, err
	}
	if len(payload) < 4 {
		return 0, nil, nil, fmt.Errorf("%w: replication payload too short (%d bytes)", ErrInvalidMessage, len(payload))
	}
	shardID := binary.LittleEndian.Uint32(payload[0:4])
	rep := n.Replica(shardID)
	if rep != nil {
		if msgID == MsgTransferPrimaryReq {
			n.mu.Lock()
			delete(n.lastShardLeases, shardID)
			n.mu.Unlock()
		}
		return rep.handleRPCPooled(ctx, msgID, payload, poolResp)
	}

	// Shard is not mounted on this node: return a clean protocol-level response.
	switch msgID {
	case MsgReplBatch:
		b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
			ShardID:     shardID,
			OK:          false,
			NeedCatchup: true,
			ErrMsg:      "shard not mounted",
		})
		return MsgReplAck, b, bp, nil
	case MsgCatchupStartReq:
		return MsgCatchupStartResp, EncodeCatchupStartResp(CatchupStartRespMsg{
			ShardID: shardID,
			OK:      false,
			ErrMsg:  ErrWrongShard.Error(),
		}), nil, nil
	case MsgCatchupLiveBatch:
		req, err := DecodeCatchupLiveBatch(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		return MsgCatchupLiveAck, EncodeCatchupLiveAck(CatchupLiveAckMsg{
			ShardID:   shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    ErrWrongShard.Error(),
		}), nil, nil
	case MsgCatchupDeltaChunkReq:
		req, err := DecodeCatchupDeltaChunkReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		return MsgCatchupDeltaChunkResp, EncodeCatchupDeltaChunkResp(CatchupDeltaChunkRespMsg{
			ShardID:   shardID,
			SessionID: req.SessionID,
			Term:      req.Term,
			ErrMsg:    ErrWrongShard.Error(),
		}), nil, nil
	case MsgCatchupBlockChunkReq, MsgCatchupAuxChunkReq:
		req, err := DecodeCatchupChunkReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		respID := MsgCatchupBlockChunkResp
		if msgID == MsgCatchupAuxChunkReq {
			respID = MsgCatchupAuxChunkResp
		}
		return respID, EncodeCatchupChunkResp(CatchupChunkRespMsg{
			ShardID:   shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    ErrWrongShard.Error(),
		}), nil, nil
	case MsgCatchupDoneReq:
		req, err := DecodeCatchupDoneReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		return MsgCatchupDoneResp, EncodeCatchupDoneResp(CatchupDoneRespMsg{
			ShardID:   shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    ErrWrongShard.Error(),
		}), nil, nil
	case MsgTransferPrimaryReq:
		return MsgTransferPrimaryResp, EncodeTransferPrimaryResp(TransferPrimaryRespMsg{
			ShardID: shardID,
			OK:      false,
			Err:     EncodeWireError(ErrNotPrimary),
		}), nil, nil
	case MsgIdemTombstoneReq:
		return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
			ShardID: shardID,
			OK:      false,
			ErrMsg:  ErrWrongShard.Error(),
		}), nil, nil
	case MsgPrimaryShrinkReq:
		return MsgPrimaryShrinkResp, EncodePrimaryShrinkResp(PrimaryShrinkRespMsg{
			ShardID: shardID,
			OK:      false,
			Err:     EncodeWireError(ErrNotPrimary),
		}), nil, nil
	default:
		return 0, nil, nil, fmt.Errorf("%w: unsupported replication msgID %d", ErrInvalidMessage, msgID)
	}
}

// --- Client RPC Dispatch (32..63) ---

type shardAccessSpec struct {
	kind             ShardKind
	routeReason      string
	notMountedReason string
	// route maps a request key to its shard.  a request without a key needs a
	// direct check of the shard kind.
	route func(tbl *Table) (expectedShardID uint32, ok bool)
	// extraHeaderCheck validates fields such as the shard ID in a queue lease
	// token.
	extraHeaderCheck func(tableVer uint64) error
}

func mountedShardMatchesKind(ms *mountedShard, kind ShardKind) bool {
	if ms == nil {
		return false
	}
	switch kind {
	case ShardKindRun:
		return ms.eng != nil
	case ShardKindIdem:
		return ms.idem != nil
	case ShardKindKV:
		return ms.kvGroup != nil
	case ShardKindQueue:
		return ms.queue != nil || ms.queueGroup != nil
	default:
		return false
	}
}

// validateShardAccess checks routing before the primary lease so a client with
// an old table can find the correct shard.
func (n *Node) validateShardAccess(hdr ClientHeader, write bool, spec shardAccessSpec) (*mountedShard, *Table, uint64, error) {
	tbl := n.currentTable()
	var (
		tableVer   uint64
		expectedID uint32
	)
	if tbl != nil {
		tableVer = tbl.Version
		if spec.route != nil {
			if expected, ok := spec.route(tbl); ok {
				expectedID = expected
				if expected != hdr.ShardID {
					return nil, tbl, 0, &WrongShardError{
						ShardID:         hdr.ShardID,
						ExpectedShardID: expected,
						TableVersion:    tableVer,
						Reason:          spec.routeReason,
					}
				}
			}
		} else if sr, ok := tbl.Shard(hdr.ShardID); !ok || sr.Kind != spec.kind {
			return nil, tbl, 0, &WrongShardError{
				ShardID:      hdr.ShardID,
				TableVersion: tableVer,
				Reason:       spec.routeReason,
			}
		}
	}
	if spec.extraHeaderCheck != nil {
		if err := spec.extraHeaderCheck(tableVer); err != nil {
			return nil, tbl, 0, err
		}
	}

	ms := n.mountedShardFast(hdr.ShardID)
	if !mountedShardMatchesKind(ms, spec.kind) {
		return nil, tbl, 0, &WrongShardError{
			ShardID:         hdr.ShardID,
			ExpectedShardID: expectedID,
			TableVersion:    tableVer,
			Reason:          spec.notMountedReason,
		}
	}

	if write {
		if err := ms.replica.CheckPrimaryWrite(); err != nil {
			return ms, tbl, 0, err
		}
		return ms, tbl, 0, nil
	}
	term, err := ms.replica.CheckPrimaryReadTerm()
	if err != nil {
		return ms, tbl, 0, err
	}
	return ms, tbl, term, nil
}

func (n *Node) validateRunShardAccess(hdr ClientHeader, runID ulid.ULID, write bool) (*mountedShard, *Table, uint64, error) {
	return n.validateShardAccess(hdr, write, shardAccessSpec{
		kind:             ShardKindRun,
		routeReason:      "run routes to a different shard",
		notMountedReason: "run shard not mounted on node",
		route: func(tbl *Table) (uint32, bool) {
			if runID == (ulid.ULID{}) {
				return 0, false
			}
			expected, _, ok := tbl.RouteRun(runID)
			return expected.ShardID, ok
		},
	})
}

func (n *Node) validateIdemShardAccess(hdr ClientHeader, accountID, idemKey string, write bool) (*mountedShard, *Table, uint64, error) {
	return n.validateShardAccess(hdr, write, shardAccessSpec{
		kind:             ShardKindIdem,
		routeReason:      "idempotency key routes to a different shard",
		notMountedReason: "idempotency shard not mounted on node",
		route: func(tbl *Table) (uint32, bool) {
			expected, ok := tbl.RouteIdem(accountID, idemKey)
			return expected.ShardID, ok
		},
	})
}

// recheckRead checks the primary lease, primary term continuity, and store
// fence again after a read returns. A read can wait for a commit or a cold
// block read, and a new primary can commit writes after this lease expires —
// even if this node later regains primaryship in a higher term (Term 1 ->
// Term 2 -> Term 3 ABA) with a fresh valid lease and an unfenced store.
// Comparing term (not epoch) rejects cross-term ABA reads while still allowing
// safe same-term membership epoch bumps.
func (ms *mountedShard) VerifyClaimReadTerm(termBefore uint64) error {
	return recheckRead(ms, termBefore, nil)
}

func (ms *mountedShard) hasMaterializablePendingFinalizesFn() func() bool {
	if ms.queueHasMatPending != nil {
		return ms.queueHasMatPending
	}
	if ms.queue == nil {
		return func() bool { return false }
	}
	return ms.queue.HasMaterializablePendingFinalizes
}

func (ms *mountedShard) primaryWriteCheckFn() func() error {
	if ms.checkPrimaryWriteFn != nil {
		return ms.checkPrimaryWriteFn
	}
	return ms.replica.CheckPrimaryWrite
}

func recheckRead(ms *mountedShard, termBefore uint64, err error) error {
	termAfter, leaseErr := ms.replica.CheckPrimaryReadTerm()
	if leaseErr != nil {
		return leaseErr
	}
	if termBefore != 0 && termAfter != termBefore {
		npe := ms.replica.notPrimaryErr(
			ms.replica.primarySnap.Load(),
			fmt.Sprintf("read term changed from %d to %d", termBefore, termAfter),
		)
		if npe.Term == 0 {
			npe.Term = termAfter
		}
		return npe
	}
	if ms.replica.store.IsFenced() {
		return engine.ErrFenced
	}
	return err
}

// mapFencedError converts pre-stage engine.ErrFenced into a NotPrimaryError
// carrying the latest primary hint so clients retry immediately against the new
// primary. Post-stage ErrMutationOutcomeUnknown errors are preserved untouched
// so clients never auto-retry non-idempotent mutations after WAL staging.
func (n *Node) mapFencedError(shardID uint32, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
		return err
	}
	if !errors.Is(err, engine.ErrFenced) && !errors.Is(err, stqueue.ErrFenced) {
		return err
	}
	tbl := n.currentTable()
	npe := &NotPrimaryError{
		ShardID: shardID,
		Reason:  err.Error(),
	}
	if tbl != nil {
		npe.TableVersion = tbl.Version
		if sr, ok := tbl.Shard(shardID); ok {
			npe.PrimaryNode = sr.Primary
			npe.Epoch = sr.Epoch
			npe.Term = sr.Term
			if sr.Primary != "" {
				npe.PrimaryAddr = n.resolveNodeAddr(tbl, sr.Primary)
			}
		}
	}
	return npe
}

func (n *Node) checkClockSkew(tbl *Table, rep *Replica, runID ulid.ULID) error {
	if runID == (ulid.ULID{}) {
		return nil
	}
	raftNowMS := rep.RaftLeaderNowMS()
	if n.cfg.RF == 1 && n.coord != nil && n.coord.IsLeader() {
		if localNowMS := n.clock.NowMS(); localNowMS > raftNowMS {
			raftNowMS = localNowMS
		}
	}
	if raftNowMS <= 0 {
		return &NotPrimaryError{
			ShardID: rep.ShardID(),
			Reason:  "leader wall-clock timestamp not yet synchronized",
		}
	}
	return tbl.CheckCreateClockSkew(runID, raftNowMS, MaxAllowedClockSkewMS)
}

type clientRPCOutcome struct {
	durationUS    uint64
	attribution   Attribution
	ms            *mountedShard
	shardKind     ShardKind
	wireErr       error
	readBytes     int64
	writeBytes    int64
	tenant        string
	namespace     string
	key           string
	kvKey         kvstore.Key
	hasKVKey      bool
	runID         ulid.ULID
	hasRunID      bool
	queueScope    [16]byte
	hasQueueScope bool
	queueGroup    [16]byte
	hasQueueGroup bool
	respBP        *[]byte
}

func runOutcome(h ClientHeader, id ulid.ULID, writePayload []byte) clientRPCOutcome {
	out := clientRPCOutcome{
		attribution: h.Attribution,
		shardKind:   ShardKindRun,
		namespace:   "run",
		runID:       id,
		hasRunID:    true,
	}
	if writePayload != nil {
		out.writeBytes = int64(len(writePayload) - h.Attribution.wireSize())
	}
	return out
}

func (n *Node) recordTopKOutcome(out *clientRPCOutcome, op rpcOp, kindIdx int, status rpcStatus, isError bool) {
	if out.ms == nil || out.ms.topk == nil {
		return
	}
	weight, sampled := out.ms.topk.ShouldSample(isError)
	if watch := n.matchWatch(out); watch != nil {
		out.ms.topk.RecordWatched(n.clock.Now(), topk.Event{
			WatchID: watch.ID, Tenant: watch.Tenant, FunctionID: watch.FunctionID, AppID: watch.AppID,
			DurationUS: out.durationUS, ShardKind: shardKindNames[kindIdx], Op: opNames[op], IsError: isError,
		})
	}
	if !sampled {
		return
	}
	tenant := out.tenant
	if account := attributionID(out.attribution.AccountID); account != "" {
		tenant = account
	}
	namespace := out.namespace
	key := out.key
	if out.hasKVKey {
		tenant = topk.FormatTenantBytes(out.kvKey.Tenant)
		namespace = string(out.kvKey.NS[:out.kvKey.NSLen])
		if out.kvKey.DirLen > 0 {
			if out.kvKey.NameLen > 0 {
				key = string(out.kvKey.Dir[:out.kvKey.DirLen]) + "/" + string(out.kvKey.Name[:out.kvKey.NameLen])
			} else {
				key = string(out.kvKey.Dir[:out.kvKey.DirLen])
			}
		} else {
			key = string(out.kvKey.Name[:out.kvKey.NameLen])
		}
	} else if out.hasQueueScope || out.hasQueueGroup {
		if out.hasQueueScope && tenant == "" {
			var tb [32]byte
			copy(tb[:16], out.queueScope[:])
			tenant = topk.FormatTenantBytes(tb)
		}
		if out.hasQueueGroup && key == "" {
			key = hex.EncodeToString(out.queueGroup[:])
		}
	} else if out.hasRunID && key == "" {
		key = out.runID.String()
	}
	var errReason string
	if isError {
		errReason = statusNames[status]
	}
	ev := topk.Event{
		DurationUS: out.durationUS,
		FunctionID: attributionID(out.attribution.FunctionID),
		AppID:      attributionID(out.attribution.AppID),
		Tenant:     tenant,
		Namespace:  namespace,
		Key:        key,
		ShardKind:  shardKindNames[kindIdx],
		Op:         opNames[op],
		IsWrite:    opIsWrite[op],
		IsError:    isError,
		ErrReason:  errReason,
		ReadBytes:  out.readBytes,
		WriteBytes: out.writeBytes,
	}
	out.ms.topk.RecordSampled(n.clock.Now(), ev, weight)
}

func (n *Node) handleClientRPC(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, *[]byte, error) {
	op := rpcOpForMsgID(msgID)
	defaultKindIdx := opShardKindIdx[op]
	n.metrics.inFlight[defaultKindIdx].Add(1)
	defer n.metrics.inFlight[defaultKindIdx].Add(-1)

	startMono := n.clock.MonoNow()
	respID, respBytes, out, encErr := n.dispatchClientRPC(ctx, msgID, payload, poolResp)
	durUS := max((n.clock.MonoNow() - startMono).Microseconds(), 0)

	effErr := out.wireErr
	if effErr == nil {
		effErr = encErr
	}
	kindIdx := defaultKindIdx
	if out.shardKind != 0 {
		kindIdx = shardKindIndex(out.shardKind)
	}
	status, _ := n.metrics.recordClientRPC(op, kindIdx, effErr, durUS, out.readBytes, out.writeBytes)
	out.durationUS = uint64(durUS)
	n.recordTopKOutcome(&out, op, kindIdx, status, effErr != nil)
	return respID, respBytes, out.respBP, encErr
}

func (n *Node) dispatchClientRPC(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, clientRPCOutcome, error) {
	switch msgID {
	case MsgCreateRun:
		req, err := DecodeCreateRunReq(payload)
		if err != nil {
			b, encErr := EncodeCreateRunResp(CreateRunResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, encErr
		}
		out := runOutcome(req.Header, req.Req.ID, payload)
		if req.Req.Keys.GlobalKey != nil {
			out.tenant = req.Req.Keys.GlobalKey.Namespace
		}
		ms, tbl, _, err := n.validateRunShardAccess(req.Header, req.Req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeCreateRunResp(CreateRunResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		if err := n.checkClockSkew(tbl, ms.replica, req.Req.ID); err != nil {
			out.wireErr = err
			b, encErr := EncodeCreateRunResp(CreateRunResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		req.Req.ReplaceIfExists = false
		sec, createErr := ms.eng.CreateRecord(ctx, req.Req)
		createErr = n.mapFencedError(req.Header.ShardID, createErr)
		out.wireErr = createErr
		var (
			hasSections bool
			respMask    record.SectionMask
		)
		switch {
		case createErr == nil:
			hasSections = true
			respMask = record.SectionMeta | record.SectionEvents | record.SectionItems | record.SectionOrder
		case errors.Is(createErr, statestore.ErrAlreadyExists):
			// Return only Meta + Order on duplicate collisions so small
			// control-lane retries against large records (>256 KiB of events or
			// items) never overflow MaxSmallFrameBytes.
			hasSections = true
			respMask = record.SectionMeta | record.SectionOrder
			sec = record.RecordSections{Meta: sec.Meta, Order: sec.Order}
		case errors.Is(createErr, statestore.ErrTombstoned):
			hasSections = true
			respMask = 0
			sec = record.RecordSections{TombstoneID: sec.TombstoneID}
		}
		b, encErr := EncodeCreateRunResp(CreateRunResp{
			Err:         EncodeWireError(createErr),
			HasSections: hasSections,
			Mask:        respMask,
			Sections:    sec,
		})
		return msgID, b, out, encErr

	case MsgExists:
		req, err := DecodeRunIDReq(payload)
		if err != nil {
			return msgID, EncodeBoolResp(false, err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, nil)
		ms, _, termBefore, err := n.validateRunShardAccess(req.Header, req.ID, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeBoolResp(false, err), out, nil
		}
		ok, err := ms.eng.RecordExists(ctx, req.ID)
		if err = recheckRead(ms, termBefore, err); err != nil {
			ok = false
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b := EncodeBoolResp(ok, err)
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, nil

	case MsgLoadSteps:
		req, err := DecodeRunIDReq(payload)
		if err != nil {
			return msgID, EncodeByteMapResp(nil, err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, nil)
		ms, _, termBefore, err := n.validateRunShardAccess(req.Header, req.ID, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeByteMapResp(nil, err), out, nil
		}
		sec, err := ms.eng.LoadSections(ctx, req.ID, record.SectionItems)
		if errors.Is(err, statestore.ErrNotFound) {
			sec.Items = map[string][]byte{}
			err = nil
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			sec = record.RecordSections{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b := EncodeByteMapResp(sec.Items, err)
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, nil

	case MsgLoadStepsWithIDs:
		req, err := DecodeLoadStepsWithIDsReq(payload)
		if err != nil {
			return msgID, EncodeByteMapResp(nil, err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, nil)
		ms, _, termBefore, err := n.validateRunShardAccess(req.Header, req.ID, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeByteMapResp(nil, err), out, nil
		}
		items, err := ms.eng.LoadItemsByID(ctx, req.ID, req.ItemIDs)
		if err = recheckRead(ms, termBefore, err); err != nil {
			items = nil
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b := EncodeByteMapResp(items, err)
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, nil

	case MsgLoadExecutionState:
		req, err := DecodeLoadSectionsReq(payload)
		if err != nil {
			return msgID, EncodeLoadSectionsResp(0, record.RecordSections{}, err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, nil)
		ms, _, termBefore, err := n.validateRunShardAccess(req.Header, req.ID, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeLoadSectionsResp(req.Mask, record.RecordSections{}, err), out, nil
		}
		sec, err := ms.eng.LoadSections(ctx, req.ID, req.Mask)
		if err = recheckRead(ms, termBefore, err); err != nil {
			sec = record.RecordSections{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b := EncodeLoadSectionsResp(req.Mask, sec, err)
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, nil

	case MsgSaveStep:
		req, err := DecodeSaveStepReq(payload)
		if err != nil {
			return msgID, EncodeBoolResp(false, err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.Req.ID, payload)
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.Req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeBoolResp(false, err), out, nil
		}
		res, err := ms.eng.AppendItem(ctx, req.Req)
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		return msgID, EncodeBoolResp(res.HasPending, err), out, nil

	case MsgSavePending:
		req, err := DecodeSavePendingReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, payload)
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeErrorResp(err), out, nil
		}
		err = n.mapFencedError(req.Header.ShardID, ms.eng.SetPending(ctx, req.ID, req.Pending))
		out.wireErr = err
		return msgID, EncodeErrorResp(err), out, nil

	case MsgUpdateMetadata:
		req, err := DecodeUpdateMetadataReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, payload)
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeErrorResp(err), out, nil
		}
		err = n.mapFencedError(req.Header.ShardID, ms.eng.UpdateRecordMeta(ctx, req.ID, req.Patch))
		out.wireErr = err
		return msgID, EncodeErrorResp(err), out, nil

	case MsgIncrementMetadataSize:
		req, err := DecodeIncrementMetadataSizeReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, payload)
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeErrorResp(err), out, nil
		}
		err = n.mapFencedError(req.Header.ShardID, ms.eng.IncrementMetaSize(ctx, req.ID, req.Delta))
		out.wireErr = err
		return msgID, EncodeErrorResp(err), out, nil

	case MsgUpdateStack:
		req, err := DecodeUpdateStackReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.ID, payload)
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeErrorResp(err), out, nil
		}
		err = fmt.Errorf("%w: order is managed via AppendItem and ReplaceIfExists", ErrInvalidCommand)
		out.wireErr = err
		return msgID, EncodeErrorResp(err), out, nil

	case MsgDeleteRun:
		req, err := DecodeDeleteRunReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.Req.ID, payload)
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.Req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeErrorResp(err), out, nil
		}
		err = n.deleteWithOutbox(ctx, ms.eng, req.Req)
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		return msgID, EncodeErrorResp(err), out, nil

	case MsgMigrateRun:
		req, err := DecodeCreateRunReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
		}
		out := runOutcome(req.Header, req.Req.ID, payload)
		if req.Req.Keys.GlobalKey != nil {
			out.tenant = req.Req.Keys.GlobalKey.Namespace
		}
		ms, _, _, err := n.validateRunShardAccess(req.Header, req.Req.ID, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeErrorResp(err), out, nil
		}
		req.Req.ReplaceIfExists = true
		_, err = ms.eng.CreateRecord(ctx, req.Req)
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		return msgID, EncodeErrorResp(err), out, nil

	case MsgDeferOp:
		return n.dispatchSubRecordOp(ctx, msgID, payload)

	case MsgInboxOp:
		return n.dispatchMailboxOp(ctx, msgID, payload)

	case MsgFinalizationClaim:
		return n.dispatchFinalizationClaim(ctx, msgID, payload)

	case MsgIdemClaim:
		req, err := DecodeIdemClaimReq(payload)
		if err != nil {
			return msgID, EncodeIdemClaimResp(IdemClaimResp{Err: EncodeWireError(err)}), clientRPCOutcome{shardKind: ShardKindIdem, wireErr: err}, nil
		}
		out := clientRPCOutcome{
			attribution: req.Header.Attribution,
			shardKind:   ShardKindIdem,
			writeBytes:  int64(len(payload) - req.Header.Attribution.wireSize()),
			tenant:      req.AccountID,
			namespace:   "idem",
			key:         req.IdemKey,
		}
		ms, tbl, _, err := n.validateIdemShardAccess(req.Header, req.AccountID, req.IdemKey, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			return msgID, EncodeIdemClaimResp(IdemClaimResp{Err: EncodeWireError(err)}), out, nil
		}
		if err := n.checkClockSkew(tbl, ms.replica, req.RunID); err != nil {
			out.wireErr = err
			return msgID, EncodeIdemClaimResp(IdemClaimResp{Err: EncodeWireError(err)}), out, nil
		}
		runID, status, err := ms.idem.Claim(ctx, req.AccountID, req.IdemKey, req.RunID, 0)
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		return msgID, EncodeIdemClaimResp(IdemClaimResp{
			Err:    EncodeWireError(err),
			RunID:  runID,
			Status: status,
		}), out, nil

	case MsgIdemLookup:
		req, err := DecodeIdemLookupReq(payload)
		if err != nil {
			return msgID, EncodeIdemClaimResp(IdemClaimResp{Err: EncodeWireError(err)}), clientRPCOutcome{shardKind: ShardKindIdem, wireErr: err}, nil
		}
		return n.dispatchIdemLookup(ctx, msgID, req)

	case MsgKVGet, MsgKVSet, MsgKVDelete, MsgKVExtend,
		MsgKVListPush, MsgKVListPeek, MsgKVListRemove, MsgKVListClear, MsgKVListStat,
		MsgKVRange:
		return n.dispatchKVClientRPC(ctx, msgID, payload)

	default:
		if msgID >= MinExtClientMsgID && msgID <= MaxExtClientMsgID {
			return n.dispatchQueueClientRPC(ctx, msgID, payload, poolResp)
		}
		err := fmt.Errorf("%w: unsupported client msgID %d", ErrInvalidMessage, msgID)
		return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
	}
}

func (n *Node) dispatchSubRecordOp(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, clientRPCOutcome, error) {
	req, err := DecodeSubRecordOpReq(payload)
	if err != nil {
		return msgID, EncodeSubRecordOpResp(SubRecordOpResp{Err: EncodeWireError(err)}), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
	}
	out := runOutcome(req.Header, req.ID, payload)
	ms, _, _, err := n.validateRunShardAccess(req.Header, req.ID, true)
	out.ms = ms
	if err != nil {
		out.wireErr = err
		return msgID, EncodeSubRecordOpResp(SubRecordOpResp{Err: EncodeWireError(err), SubOp: req.SubOp}), out, nil
	}

	resp := SubRecordOpResp{SubOp: req.SubOp}
	switch req.SubOp {
	case SubRecordOpPut:
		err = ms.eng.PutSubRecord(ctx, req.ID, req.Put)
	case SubRecordOpSetStatus:
		err = ms.eng.SetSubRecordStatus(ctx, req.ID, req.Key, req.Status, req.DropPayload)
	default:
		err = fmt.Errorf("%w: unknown sub-record sub-op %d", ErrInvalidMessage, req.SubOp)
	}
	err = n.mapFencedError(req.Header.ShardID, err)
	out.wireErr = err
	resp.Err = EncodeWireError(err)
	return msgID, EncodeSubRecordOpResp(resp), out, nil
}

func (n *Node) dispatchMailboxOp(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, clientRPCOutcome, error) {
	req, err := DecodeMailboxOpReq(payload)
	if err != nil {
		b, encErr := EncodeMailboxOpResp(MailboxOpResp{Err: EncodeWireError(err)})
		return msgID, b, clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, encErr
	}
	out := runOutcome(req.Header, req.ID, payload)
	ms, _, _, err := n.validateRunShardAccess(req.Header, req.ID, true)
	out.ms = ms
	if err != nil {
		out.wireErr = err
		b, encErr := EncodeMailboxOpResp(MailboxOpResp{Err: EncodeWireError(err), SubOp: req.SubOp})
		return msgID, b, out, encErr
	}

	resp := MailboxOpResp{SubOp: req.SubOp}
	switch req.SubOp {
	case MailboxOpSaveItem:
		resp.Wake, err = ms.eng.SaveMailboxItem(ctx, req.ID, req.Append)
	case MailboxOpRecordWait:
		resp.Wake, err = ms.eng.RecordMailboxWait(ctx, req.ID, req.Wait)
	case MailboxOpTimeoutWait:
		resp.Wake, err = ms.eng.TimeoutMailboxWait(ctx, req.ID, req.Mailbox, req.WaitID, req.Data)
	case MailboxOpClose:
		resp.Wake, resp.HasPending, err = ms.eng.CloseMailbox(ctx, req.ID, req.Closing)
	case MailboxOpDeleteWait:
		err = ms.eng.DeleteMailboxWait(ctx, req.ID, req.Mailbox, req.WaitID)
	default:
		err = fmt.Errorf("%w: unknown mailbox sub-op %d", ErrInvalidMessage, req.SubOp)
	}
	err = n.mapFencedError(req.Header.ShardID, err)
	out.wireErr = err
	resp.Err = EncodeWireError(err)
	b, encErr := EncodeMailboxOpResp(resp)
	return msgID, b, out, encErr
}

func (n *Node) handleFinalizationClaim(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	id, b, _, err := n.dispatchFinalizationClaim(ctx, msgID, payload)
	return id, b, err
}

func (n *Node) dispatchFinalizationClaim(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, clientRPCOutcome, error) {
	req, err := DecodeFinalizationClaimReq(payload)
	if err != nil {
		return msgID, EncodeFinalizationClaimResp(FinalizationClaimResp{Err: EncodeWireError(err)}), clientRPCOutcome{shardKind: ShardKindRun, wireErr: err}, nil
	}
	out := runOutcome(req.Header, req.RouteID, payload)
	// every node answers the reserved renew sub-op with an error, so the
	// request never changes a claim and is not sent to another node.
	if req.SubOp == FinalizationClaimRenew {
		err = fmt.Errorf("%w: finalization claim renew is not supported", ErrInvalidMessage)
		out.wireErr = err
		return msgID, EncodeFinalizationClaimResp(FinalizationClaimResp{
			Err: EncodeWireError(err),
		}), out, nil
	}
	ms, _, _, err := n.validateRunShardAccess(req.Header, req.RouteID, true)
	out.ms = ms
	if err != nil {
		out.wireErr = err
		return msgID, EncodeFinalizationClaimResp(FinalizationClaimResp{Err: EncodeWireError(err)}), out, nil
	}

	// Rolling-upgrade safety: durable per-run claim leases were removed from the
	// Run engine (finalization is at-least-once), so older clients sending
	// Acquire/Release RPCs receive no-op success responses.
	switch req.SubOp {
	case FinalizationClaimAcquire:
		return msgID, EncodeFinalizationClaimResp(FinalizationClaimResp{
			Claimed: true,
		}), out, nil

	case FinalizationClaimRelease:
		return msgID, EncodeFinalizationClaimResp(FinalizationClaimResp{}), out, nil

	default:
		err = fmt.Errorf("%w: unknown finalization claim sub-op %d", ErrInvalidMessage, req.SubOp)
		out.wireErr = err
		return msgID, EncodeFinalizationClaimResp(FinalizationClaimResp{
			Err: EncodeWireError(err),
		}), out, nil
	}
}

func (n *Node) dispatchIdemLookup(ctx context.Context, msgID uint8, req IdemLookupReq) (uint8, []byte, clientRPCOutcome, error) {
	out := clientRPCOutcome{
		attribution: req.Header.Attribution,
		shardKind:   ShardKindIdem,
		tenant:      req.Namespace,
		namespace:   "idem",
		key:         req.Key,
	}
	ms, _, termBefore, err := n.validateIdemShardAccess(req.Header, req.Namespace, req.Key, false)
	out.ms = ms
	if err != nil {
		out.wireErr = err
		return msgID, EncodeIdemClaimResp(IdemClaimResp{Err: EncodeWireError(err)}), out, nil
	}
	runID, status, err := ms.idem.LookupContext(ctx, req.Namespace, req.Key)
	if err = recheckRead(ms, termBefore, err); err != nil {
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		return msgID, EncodeIdemClaimResp(IdemClaimResp{Err: EncodeWireError(err)}), out, nil
	}
	b := EncodeIdemClaimResp(IdemClaimResp{
		RunID:  runID,
		Status: status,
	})
	out.readBytes = int64(len(b))
	return msgID, b, out, nil
}

// --- Async IdemShard Tombstone Propagation ---

// tombstoneQueueDepth returns total occupied tombstone outbox slots across all
// lanes (pre-commit delete reservations plus queued keys).
func (n *Node) tombstoneQueueDepth() int64 {
	var total int64
	for i := range n.tombstoneSlots {
		if d := n.tombstoneSlots[i].Load(); d > 0 {
			total += d
		}
	}
	return total
}

func tombstoneLaneForItem(tbl *Table, item engine.DeletedTombstoneInfo) uint32 {
	if tbl != nil && len(tbl.IdemShardIDs) > 0 {
		if row, ok := tbl.RouteIdem(item.GlobalKey.Namespace, item.GlobalKey.Key); ok {
			return row.ShardID % defaultIdemTombstoneMaxLanes
		}
	}
	return 0
}

func (n *Node) getOrCreateTombstoneLane(laneID uint32) (chan engine.DeletedTombstoneInfo, bool) {
	n.tombstoneMu.Lock()
	defer n.tombstoneMu.Unlock()
	if ch, ok := n.tombstoneLanes[laneID]; ok {
		return ch, true
	}
	if n.nodeCtx == nil || n.nodeCtx.Err() != nil {
		return nil, false
	}
	ch := make(chan engine.DeletedTombstoneInfo, defaultIdemTombstoneShardQueue)
	startedAny := false
	for range defaultIdemTombstoneWorkersPerShard {
		if n.startBGGoroutine(func() { n.tombstoneWorkerLoop(laneID, ch) }) {
			startedAny = true
		}
	}
	if !startedAny {
		return nil, false
	}
	if n.tombstoneLanes == nil {
		n.tombstoneLanes = make(map[uint32]chan engine.DeletedTombstoneInfo)
	}
	n.tombstoneLanes[laneID] = ch
	return ch, true
}

func (n *Node) tombstoneWorkerLoop(laneID uint32, ch chan engine.DeletedTombstoneInfo) {
	for {
		if n.nodeCtx.Err() != nil {
			return
		}
		select {
		case <-n.nodeCtx.Done():
			return
		case item := <-ch:
			n.tombstoneSlots[laneID].Add(-1)
			n.tombstoneQueued.Add(-1)
			if n.nodeCtx.Err() != nil {
				n.finishPendingTombstone()
				return
			}
			n.deliverIdemTombstoneWithRetry(n.nodeCtx, item)
			n.finishPendingTombstone()
		}
	}
}

func (n *Node) finishPendingTombstone() {
	if n.tombstonePending.Add(-1) == 0 {
		n.tombstoneDrainMu.Lock()
		if n.tombstoneDrainCh != nil {
			close(n.tombstoneDrainCh)
			n.tombstoneDrainCh = nil
		}
		n.tombstoneDrainMu.Unlock()
	}
}

// DrainTombstones waits until all queued and in-flight async Delete -> IdemShard
// tombstones have finished delivery, or until ctx or the node context ends.
func (n *Node) DrainTombstones(ctx context.Context) error {
	for {
		if n.tombstonePending.Load() == 0 {
			return nil
		}
		n.tombstoneDrainMu.Lock()
		if n.tombstonePending.Load() == 0 {
			n.tombstoneDrainMu.Unlock()
			return nil
		}
		ch := n.tombstoneDrainCh
		if ch == nil {
			ch = make(chan struct{})
			n.tombstoneDrainCh = ch
		}
		n.tombstoneDrainMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-n.nodeCtx.Done():
			return n.nodeCtx.Err()
		}
	}
}

var errTombstoneOutboxFull = &shard.OverloadError{Reason: shard.OverloadBackpressure, Detail: "tombstone outbox full"}

type tombstoneReservation struct {
	lane uint32
	item engine.DeletedTombstoneInfo
}

// deleteWithOutbox reserves space for every key before the delete enters
// the WAL.  a full lane cannot block the record lock or leave a committed
// delete without space for its tombstones.
func (n *Node) deleteWithOutbox(ctx context.Context, eng *engine.Engine, req record.DeleteRecordReq) error {
	if req.SkipOutbox {
		return eng.DeleteRecord(ctx, req)
	}
	tbl := n.currentTable()
	var slots []tombstoneReservation
	reserve := func(info engine.DeletedTombstoneInfo, key record.GlobalKeyRef) error {
		if key.Key == "" {
			return nil
		}
		info.GlobalKey = key
		info.PrevGlobalKeys = nil
		lane := tombstoneLaneForItem(tbl, info)
		if !n.reserveTombstoneSlot(lane) {
			return errTombstoneOutboxFull
		}
		slots = append(slots, tombstoneReservation{lane: lane, item: info})
		return nil
	}
	err := eng.DeleteRecordWithAdmission(ctx, req, func(info engine.DeletedTombstoneInfo) error {
		if err := reserve(info, info.GlobalKey); err != nil {
			return err
		}
		for _, key := range info.PrevGlobalKeys {
			if key != info.GlobalKey {
				if err := reserve(info, key); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errTombstoneOutboxFull) {
			n.metrics.recordTombstoneRetry("backpressure")
		}
		for _, slot := range slots {
			n.tombstoneSlots[slot.lane].Add(-1)
		}
		return err
	}
	for i, slot := range slots {
		if !n.enqueueReservedTombstone(slot) {
			for _, unused := range slots[i:] {
				n.tombstoneSlots[unused.lane].Add(-1)
			}
			n.tombstoneDroppedTotal.Add(uint64(len(slots) - i))
			return fmt.Errorf("%w: node closed before tombstone enqueue", engine.ErrMutationOutcomeUnknown)
		}
	}
	return nil
}

// reserveTombstoneSlot counts both queued keys and keys in pending deletes.
// only a worker that took a key or a caller that did not send it frees a slot.
func (n *Node) reserveTombstoneSlot(lane uint32) bool {
	slots := &n.tombstoneSlots[lane]
	if slots.Add(1) <= defaultIdemTombstoneShardQueue {
		return true
	}
	slots.Add(-1)
	return false
}

func (n *Node) enqueueReservedTombstone(slot tombstoneReservation) bool {
	ch, ok := n.getOrCreateTombstoneLane(slot.lane)
	if !ok || n.nodeCtx.Err() != nil {
		return false
	}
	n.tombstonePending.Add(1)
	n.tombstoneQueued.Add(1)
	ch <- slot.item
	return true
}

func (n *Node) onReemitIdemTombstone(ctx context.Context, info engine.DeletedTombstoneInfo) {
	if info.GlobalKey.Key != "" {
		n.deliverIdemTombstoneWithRetry(ctx, info)
	}
	for _, prevKey := range info.PrevGlobalKeys {
		if prevKey.Key == "" || prevKey == info.GlobalKey {
			continue
		}
		item := info
		item.GlobalKey = prevKey
		item.PrevGlobalKeys = nil
		n.deliverIdemTombstoneWithRetry(ctx, item)
	}
}

func idemTombstoneRetryDelay(backoff time.Duration, runID ulid.ULID, attempt int) time.Duration {
	if backoff <= 0 {
		return 0
	}
	// Deterministic [-20%, 0%] jitter derived from runID + attempt so concurrent
	// retries across runs spread out without breaking SimClock determinism.
	h := uint64(runID[15]) ^ (uint64(runID[14]) << 8) ^ uint64(attempt+1)*0x9e3779b97f4a7c15
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	maxSub := backoff / 5
	if maxSub <= 0 {
		return backoff
	}
	return backoff - time.Duration(h%uint64(maxSub+1))
}

func shouldRefreshTableForTombstoneErr(rpcErr error, respErrMsg string) bool {
	if rpcErr != nil {
		return true
	}
	if respErrMsg == "" {
		return false
	}
	return strings.Contains(respErrMsg, ErrNotPrimary.Error()) ||
		strings.Contains(respErrMsg, engine.ErrFenced.Error()) ||
		strings.Contains(respErrMsg, ErrWrongShard.Error()) ||
		strings.Contains(respErrMsg, ErrReplicaClosed.Error()) ||
		strings.Contains(respErrMsg, engine.ErrEngineClosed.Error()) ||
		strings.Contains(respErrMsg, "not an idempotency shard") ||
		strings.Contains(respErrMsg, "fenced")
}

func isPermanentIdemTombstoneErr(respErrMsg string) bool {
	return respErrMsg != "" && strings.Contains(respErrMsg, statestore.ErrInvalidArg.Error())
}

// triggerAsyncTableRefresh asynchronously refreshes the node's routing table
// when an RPC hits stale routing (ErrNotPrimary, ErrFenced, no primary, or
// connection error). Throttled by minTableRefreshInterval and coalesced via
// tableRefreshRunning so bursts of failing retries cannot trigger a storm.
func (n *Node) triggerAsyncTableRefresh() {
	if n.coord == nil || n.nodeCtx == nil || n.nodeCtx.Err() != nil {
		return
	}
	nowMono := n.clock.MonoNow()
	prev := n.tableRefreshLastMono.Load()
	if prev > 0 && nowMono-time.Duration(prev-1) < minTableRefreshInterval {
		return
	}
	if !n.tableRefreshLastMono.CompareAndSwap(prev, int64(nowMono)+1) {
		return
	}

	if refresher, ok := n.coord.(interface {
		RefreshTable(context.Context) (*Table, error)
	}); ok {
		if !n.tableRefreshRunning.CompareAndSwap(false, true) {
			return
		}
		started := n.startBGGoroutine(func() {
			defer n.tableRefreshRunning.Store(false)
			refCtx, cancel := withClockTimeout(n.nodeCtx, n.clock, 2*time.Second)
			defer cancel()
			if tbl, err := refresher.RefreshTable(refCtx); err == nil && tbl != nil {
				n.advanceTable(tbl, false)
			}
		})
		if !started {
			n.tableRefreshRunning.Store(false)
		}
		return
	}

	// Local coordinator: pull any newer committed table immediately and nudge
	// reportLoop (if started) so a Raft follower can also learn a newer table
	// from the leader's ReportReply.
	_ = n.currentTable()
	select {
	case n.reportWakeCh <- struct{}{}:
	default:
	}
}

// deliverIdemTombstoneWithRetry reports whether the Idem shard acked the
// tombstone.
func (n *Node) deliverIdemTombstoneWithRetry(ctx context.Context, info engine.DeletedTombstoneInfo) bool {
	if info.GlobalKey.Key == "" || n.transport == nil {
		return true
	}

	// Bind delivery to both caller ctx and n.nodeCtx so Node.Close() aborts
	// in-flight RPCs and retry sleeps immediately without hanging.
	deliverCtx := ctx
	if n.nodeCtx != nil && ctx != n.nodeCtx {
		var cancelDeliver context.CancelFunc
		deliverCtx, cancelDeliver = context.WithCancel(ctx)
		stopAfter := context.AfterFunc(n.nodeCtx, cancelDeliver)
		defer func() {
			stopAfter()
			cancelDeliver()
		}()
	}

	backoff := defaultIdemTombstoneInitialBackoff
	var (
		lastErr        error
		lastErrMsg     string
		lastFailReason = "rpc_err"
		attempts       int
	)

	for attempt := range defaultIdemTombstoneAttempts {
		if deliverCtx.Err() != nil || (n.nodeCtx != nil && n.nodeCtx.Err() != nil) {
			return false
		}
		attempts = attempt + 1
		tbl := n.currentTable()
		if tbl == nil || len(tbl.IdemShardIDs) == 0 {
			return true
		}

		var (
			rpcErr     error
			respErrMsg string
			refresh    bool
			permanent  bool
			noPrimary  bool
		)

		idemRow, ok := tbl.RouteIdem(info.GlobalKey.Namespace, info.GlobalKey.Key)
		if !ok || idemRow.Primary == "" {
			noPrimary = true
			respErrMsg = "no primary for idem shard"
			refresh = true
		} else {
			addr := n.resolveNodeAddr(tbl, idemRow.Primary)
			payload := EncodeIdemTombstoneReq(IdemTombstoneReqMsg{
				ShardID:       idemRow.ShardID,
				AccountID:     info.GlobalKey.Namespace,
				IdemKey:       info.GlobalKey.Key,
				RunID:         info.RunID,
				OrigExpiresMS: info.ExpiresAtMS,
			})
			callCtx, cancel := withClockTimeout(deliverCtx, n.clock, 2*time.Second)
			respID, respBytes, err := n.transport.Call(callCtx, addr, MsgIdemTombstoneReq, payload)
			cancel()
			if err == nil && respID == MsgIdemTombstoneResp {
				if resp, decErr := DecodeIdemTombstoneResp(respBytes); decErr == nil {
					if resp.OK {
						n.metrics.recordTombstoneDelivered()
						return true
					}
					respErrMsg = resp.ErrMsg
				} else {
					rpcErr = decErr
				}
			} else if err != nil {
				rpcErr = err
			} else {
				rpcErr = fmt.Errorf("%w: unexpected idem tombstone response id %d", ErrInvalidMessage, respID)
			}
			refresh = shouldRefreshTableForTombstoneErr(rpcErr, respErrMsg)
			permanent = rpcErr == nil && isPermanentIdemTombstoneErr(respErrMsg)
		}

		if deliverCtx.Err() != nil || (n.nodeCtx != nil && n.nodeCtx.Err() != nil) {
			return false
		}

		lastErr = rpcErr
		lastErrMsg = respErrMsg
		lastFailReason = classifyTombstoneFailReason(noPrimary, rpcErr, respErrMsg, permanent)

		if permanent {
			n.metrics.recordTombstoneRetry("exhausted")
			break
		}
		if refresh {
			n.triggerAsyncTableRefresh()
		}
		if attempt+1 < defaultIdemTombstoneAttempts {
			n.metrics.recordTombstoneRetry("retry")
			delay := idemTombstoneRetryDelay(backoff, info.RunID, attempt)
			if err := sleepClock(deliverCtx, n.clock, delay); err != nil {
				return false
			}
			backoff = min(backoff*2, defaultIdemTombstoneMaxBackoff)
		} else {
			n.metrics.recordTombstoneRetry("exhausted")
		}
	}
	n.tombstoneExhaustedTotal.Add(1)
	if lastErr != nil {
		n.setLastTombstoneErr(lastErr.Error())
	} else if lastErrMsg != "" {
		n.setLastTombstoneErr(lastErrMsg)
	}
	metrics.IncrStatestoreTombstoneOutboxFailuresCounter(context.Background(), 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags:    map[string]any{"reason": lastFailReason},
	})
	// the Idem shard keeps the key live for the deleted run, so a duplicate
	// event can create the run again.
	n.log().Error("cluster: idem tombstone delivery failed",
		"node_id", n.cfg.NodeID,
		"run_id", info.RunID,
		"namespace", info.GlobalKey.Namespace,
		"reason", lastFailReason,
		"attempts", attempts,
		"err", lastErr,
		"resp_err", lastErrMsg,
	)
	return false
}

// noteRecoveredIdemShards marks each Idem shard whose primary or term differs
// between cur and next.  idemRecoveryReemitLoop then resends recent Idem
// tombstones to it.  tombstones that failed while that shard had no reachable
// primary are otherwise lost.
func (n *Node) noteRecoveredIdemShards(cur, next *Table) {
	if cur == nil || next == nil {
		return
	}
	var marked bool
	for _, sid := range next.IdemShardIDs {
		row, ok := next.Shard(sid)
		if !ok || row.Primary == "" {
			continue
		}
		old, ok := cur.Shard(sid)
		if ok && old.Primary == row.Primary && old.Term == row.Term {
			continue
		}
		n.idemReemitMu.Lock()
		if n.idemReemitPending == nil {
			n.idemReemitPending = make(map[uint32]struct{})
		}
		n.idemReemitPending[sid] = struct{}{}
		n.idemReemitMu.Unlock()
		marked = true
	}
	if marked {
		select {
		case n.idemReemitWake <- struct{}{}:
		default:
		}
	}
}

func (n *Node) idemRecoveryReemitLoop() {
	for {
		select {
		case <-n.nodeCtx.Done():
			return
		case <-n.idemReemitWake:
		}
		n.idemReemitMu.Lock()
		pending := n.idemReemitPending
		n.idemReemitPending = nil
		n.idemReemitMu.Unlock()
		for sid := range pending {
			n.reemitIdemTombstonesForShard(sid)
		}
	}
}

// reemitIdemTombstonesForShard resends the Idem tombstones of keyed deletes
// from the last idemRecoveryReemitWindow, from every Run shard this node is
// primary for, to Idem shard idemShardID.  the Idem shard ignores a tombstone
// it already has.
func (n *Node) reemitIdemTombstonesForShard(idemShardID uint32) {
	since := n.clock.Now().Add(-idemRecoveryReemitWindow)
	n.mu.RLock()
	engines := make([]*engine.Engine, 0, len(n.replicas))
	for _, ms := range n.replicas {
		if ms.kind == ShardKindRun && ms.eng != nil && ms.replica != nil && ms.replica.Mode() == ModePrimary {
			engines = append(engines, ms.eng)
		}
	}
	n.mu.RUnlock()

	for _, eng := range engines {
		for _, info := range eng.ScanRecentDeletedTombstones(since) {
			keys := make([]record.GlobalKeyRef, 0, 1+len(info.PrevGlobalKeys))
			if info.GlobalKey.Key != "" {
				keys = append(keys, info.GlobalKey)
			}
			for _, k := range info.PrevGlobalKeys {
				if k.Key != "" && k != info.GlobalKey {
					keys = append(keys, k)
				}
			}
			for _, k := range keys {
				if n.nodeCtx.Err() != nil {
					return
				}
				row, ok := n.currentTable().RouteIdem(k.Namespace, k.Key)
				if !ok || row.ShardID != idemShardID {
					continue
				}
				item := info
				item.GlobalKey = k
				item.PrevGlobalKeys = nil
				// a failed delivery means the Idem shard is down again.  the next
				// primary or term change starts the resend again.
				if !n.deliverIdemTombstoneWithRetry(n.nodeCtx, item) {
					metrics.IncrStatestoreTombstoneReemitRunsCounter(context.Background(), 1, metrics.CounterOpt{
						PkgName: storemetrics.PkgName,
						Tags:    map[string]any{"result": "err"},
					})
					if n.nodeCtx.Err() == nil && !n.isClosed() && n.tombstoneReemitWarn != nil {
						mono, wall := n.clockTimes()
						if shouldLog, consecutive, suppressed := n.tombstoneReemitWarn.Fail(mono, wall, errors.New("tombstone recovery reemit aborted")); shouldLog {
							n.log().Warn("cluster: idem tombstone recovery reemit aborted",
								"node_id", n.cfg.NodeID,
								"idem_shard_id", idemShardID,
								"run_id", item.RunID,
								"consecutive_errs", consecutive,
								"suppressed", suppressed,
							)
						}
					}
					return
				}
			}
		}
	}
	if n.nodeCtx.Err() == nil {
		metrics.IncrStatestoreTombstoneReemitRunsCounter(context.Background(), 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"result": "ok"},
		})
		if n.tombstoneReemitWarn != nil {
			if recovered, prevConsec, suppressed := n.tombstoneReemitWarn.Succeed(); recovered {
				n.log().Info("cluster: idem tombstone recovery reemit recovered",
					"node_id", n.cfg.NodeID,
					"idem_shard_id", idemShardID,
					"prev_consecutive_errs", prevConsec,
					"suppressed", suppressed,
				)
			}
		}
	}
}

// --- Coordinator RPC Dispatch (64..95) ---

func (n *Node) handleCoordinatorRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	if n.coord == nil {
		err := errors.New("cluster: coordinator not configured on node")
		switch msgID {
		case MsgReportReq:
			b, encErr := EncodeReportResp(ReportReply{}, err)
			return MsgReportResp, b, encErr
		case MsgProposeReq:
			b, encErr := EncodeProposeResp(nil, err)
			return MsgProposeResp, b, encErr
		case MsgGetTableReq:
			req, decErr := DecodeGetTableReq(payload)
			if decErr != nil {
				b, encErr := EncodeGetTableResp(nil, "", decErr)
				return MsgGetTableResp, b, encErr
			}
			if req.Linearizable {
				b, encErr := EncodeGetTableResp(nil, "", err)
				return MsgGetTableResp, b, encErr
			}
			b, encErr := EncodeGetTableResp(n.currentTable(), "", nil)
			return MsgGetTableResp, b, encErr
		case MsgWatchTableReq:
			b, encErr := EncodeWatchTableResp(n.currentTable(), "", err)
			return MsgWatchTableResp, b, encErr
		case MsgLeaderTimeoutShrinkReq:
			return MsgLeaderTimeoutShrinkResp, EncodeLeaderTimeoutShrinkResp(LeaderTimeoutShrinkRespMsg{
				OK:  false,
				Err: EncodeWireError(err),
			}), nil
		default:
			return 0, nil, fmt.Errorf("%w: unsupported coordinator msgID %d", ErrInvalidMessage, msgID)
		}
	}

	switch msgID {
	case MsgReportReq:
		rep, err := DecodeReportReq(payload)
		if err != nil {
			b, encErr := EncodeReportResp(ReportReply{}, err)
			return MsgReportResp, b, encErr
		}
		reply, err := n.coord.Report(ctx, rep)
		if errors.Is(err, ErrNotLeader) {
			err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		b, encErr := EncodeReportResp(reply, err)
		return MsgReportResp, b, encErr

	case MsgProposeReq:
		cmd, err := DecodeProposeReq(payload)
		if err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return MsgProposeResp, b, encErr
		}
		if err := n.checkExpandAntiFlapGate(cmd); err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return MsgProposeResp, b, encErr
		}
		tbl, err := n.coord.Propose(ctx, cmd)
		if errors.Is(err, ErrNotLeader) {
			err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		b, encErr := EncodeProposeResp(tbl, err)
		return MsgProposeResp, b, encErr

	case MsgGetTableReq:
		req, err := DecodeGetTableReq(payload)
		if err != nil {
			b, encErr := EncodeGetTableResp(nil, "", err)
			return MsgGetTableResp, b, encErr
		}
		if req.Linearizable {
			authCoord, ok := n.coord.(interface {
				GetAuthoritativeTable(context.Context) (*Table, error)
			})
			if !ok {
				err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
				b, encErr := EncodeGetTableResp(nil, n.coord.LeaderAddr(), err)
				return MsgGetTableResp, b, encErr
			}
			tbl, err := authCoord.GetAuthoritativeTable(ctx)
			if errors.Is(err, ErrNotLeader) {
				err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
			}
			b, encErr := EncodeGetTableResp(tbl, n.coord.LeaderAddr(), err)
			return MsgGetTableResp, b, encErr
		}
		tbl := n.coord.Table()
		if tbl == nil {
			tbl = n.currentTable()
		}
		b, encErr := EncodeGetTableResp(tbl, n.coord.LeaderAddr(), nil)
		return MsgGetTableResp, b, encErr

	case MsgWatchTableReq:
		req, err := DecodeWatchTableReq(payload)
		if err != nil {
			b, encErr := EncodeWatchTableResp(nil, "", err)
			return MsgWatchTableResp, b, encErr
		}
		timeoutMS := req.TimeoutMS
		if timeoutMS <= 0 {
			timeoutMS = 5000
		}
		if timeoutMS > 30000 {
			timeoutMS = 30000
		}
		watchCtx, cancel := withClockTimeout(ctx, n.clock, time.Duration(timeoutMS)*time.Millisecond)
		tbl, err := n.coord.Watch(watchCtx, req.AfterVersion)
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(watchCtx), context.DeadlineExceeded)
		cancel()
		if err != nil && timedOut && ctx.Err() == nil {
			err = nil
		}
		if err == nil && tbl == nil {
			// a new version can arrive as the watch timer expires.
			tbl = n.coord.Table()
		}
		if tbl != nil && tbl.Version <= req.AfterVersion {
			tbl = nil
		}
		b, encErr := EncodeWatchTableResp(tbl, n.coord.LeaderAddr(), err)
		return MsgWatchTableResp, b, encErr

	case MsgLeaderTimeoutShrinkReq:
		req, err := DecodeLeaderTimeoutShrinkReq(payload)
		if err != nil {
			return MsgLeaderTimeoutShrinkResp, EncodeLeaderTimeoutShrinkResp(LeaderTimeoutShrinkRespMsg{
				OK:  false,
				Err: EncodeWireError(err),
			}), nil
		}
		if !n.coord.IsLeader() {
			return MsgLeaderTimeoutShrinkResp, EncodeLeaderTimeoutShrinkResp(LeaderTimeoutShrinkRespMsg{
				ShardID: req.ShardID,
				OK:      false,
				Err:     EncodeWireError(&NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}),
			}), nil
		}
		var shrinkErr error
		if n.cfg.Controller != nil {
			shrinkErr = n.cfg.Controller.ProposeTimeoutShrink(
				ctx,
				req.ShardID,
				req.FollowerID,
				req.ProposerNodeID,
				req.ProposerBootID,
				req.ExpectedTerm,
				req.ExpectedEpoch,
			)
		} else {
			_, shrinkErr = n.coord.Propose(ctx, Command{
				Type:           CmdShrinkInSync,
				ShardID:        req.ShardID,
				ExpectedEpoch:  req.ExpectedEpoch,
				ExpectedTerm:   req.ExpectedTerm,
				ProposerNodeID: req.ProposerNodeID,
				ProposerBootID: req.ProposerBootID,
				NodeID:         req.FollowerID,
			})
		}
		if errors.Is(shrinkErr, ErrNotLeader) {
			shrinkErr = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		return MsgLeaderTimeoutShrinkResp, EncodeLeaderTimeoutShrinkResp(LeaderTimeoutShrinkRespMsg{
			ShardID: req.ShardID,
			OK:      shrinkErr == nil,
			Err:     EncodeWireError(shrinkErr),
		}), nil

	default:
		return 0, nil, fmt.Errorf("%w: unsupported coordinator msgID %d", ErrInvalidMessage, msgID)
	}
}

// --- Admin RPC Dispatch (96..127) ---

func (n *Node) handleAdminRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	switch msgID {
	case MsgAdminAddEpoch:
		req, err := DecodeAdminAddEpochReq(payload)
		if err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return msgID, b, encErr
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return msgID, b, encErr
		}
		tbl, err := n.coord.Propose(ctx, Command{
			Type:        CmdAddEpoch,
			StartMS:     req.StartMS,
			LeaderNowMS: n.clock.NowMS(),
			EpochShards: req.Shards,
		})
		if errors.Is(err, ErrNotLeader) {
			err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		b, encErr := EncodeProposeResp(tbl, err)
		return msgID, b, encErr

	case MsgAdminTransferPrimary:
		req, err := DecodeAdminTransferPrimaryReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		err = n.executeTransferPrimary(ctx, req.ShardID, req.ToNodeID)
		return msgID, EncodeErrorResp(err), nil

	case MsgAdminMoveShard:
		req, err := DecodeAdminMoveShardReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		err = n.executeMoveShard(ctx, req.ShardID, req.FromNodeID, req.ToNodeID)
		return msgID, EncodeErrorResp(err), nil

	case MsgAdminMovePartition:
		return n.handleAdminMovePartition(ctx, payload)

	case MsgAdminDrainNode:
		req, err := DecodeAdminDrainNodeReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		drain := req.Drain
		_, err = n.coord.Propose(ctx, Command{
			Type:   CmdSetNodeDegraded,
			NodeID: req.NodeID,
			Drain:  &drain,
		})
		if errors.Is(err, ErrNotLeader) {
			err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		return msgID, EncodeErrorResp(err), nil

	case MsgAdminForceRemoveMember:
		req, err := DecodeAdminForceRemoveMemberReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		err = n.executeForceRemoveMember(ctx, req.ShardID, req.NodeID)
		return msgID, EncodeErrorResp(err), nil

	case MsgAdminForceElect:
		req, err := DecodeAdminForceElectReq(payload)
		if err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			return msgID, EncodeErrorResp(err), nil
		}
		err = n.executeForceElect(ctx, req.ShardID, req.CandidateNodeID, req.AllowDataLoss)
		return msgID, EncodeErrorResp(err), nil

	case MsgAdminRemoveNode:
		req, err := DecodeAdminRemoveNodeReq(payload)
		if err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return msgID, b, encErr
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return msgID, b, encErr
		}
		tbl, err := n.coord.Propose(ctx, Command{
			Type:   CmdRemoveNode,
			NodeID: req.NodeID,
		})
		if errors.Is(err, ErrNotLeader) {
			err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		b, encErr := EncodeProposeResp(tbl, err)
		return msgID, b, encErr

	case MsgAdminClearNodeDegraded:
		req, err := DecodeAdminClearNodeDegradedReq(payload)
		if err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return msgID, b, encErr
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			b, encErr := EncodeProposeResp(nil, err)
			return msgID, b, encErr
		}
		if curTbl := n.coord.Table(); curTbl != nil {
			if row, ok := curTbl.Node(req.NodeID); ok && row.Removed {
				b, encErr := EncodeProposeResp(nil, fmt.Errorf("%w: node %q is permanently removed", ErrInvalidCommand, req.NodeID))
				return msgID, b, encErr
			}
		}
		tbl, err := n.coord.Propose(ctx, Command{
			Type:     CmdSetNodeDegraded,
			NodeID:   req.NodeID,
			Degraded: new(false),
		})
		if err == nil && n.cfg.Controller != nil {
			n.cfg.Controller.ClearShrinkHistory(req.NodeID)
		}
		if errors.Is(err, ErrNotLeader) {
			err = &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		b, encErr := EncodeProposeResp(tbl, err)
		return msgID, b, encErr

	case MsgAdminStatus, MsgAdminDebugRaft, MsgAdminDebugReports,
		MsgAdminDebugShard, MsgAdminDebugShards, MsgAdminDebugReady,
		MsgAdminDebugTopK, MsgAdminDebugTenant, MsgAdminWatchLatency, MsgAdminPrepareRestart:
		if h := n.adminDebugHandler.Load(); h != nil && *h != nil {
			return (*h)(ctx, msgID, payload)
		}
		return msgID, EncodeErrorResp(fmt.Errorf("%w: admin debug handler not registered", ErrInvalidMessage)), nil

	default:
		return msgID, EncodeErrorResp(fmt.Errorf("%w: unsupported admin msgID %d", ErrInvalidMessage, msgID)), nil
	}
}

// checkExpandAntiFlapGate enforces the leader controller's in-memory anti-flap
// cooldown and latency hysteresis for CmdBeginExpand and CmdExpandInSync
// proposals after pre-checking shard/node invariants so stale, duplicate,
// table-ineligible, or non-leader proposals fall through to Raft and return
// their canonical errors.
func (n *Node) checkExpandAntiFlapGate(cmd Command) error {
	if cmd.Type != CmdBeginExpand && cmd.Type != CmdExpandInSync {
		return nil
	}
	if n.coord == nil || !n.coord.IsLeader() || n.cfg.Controller == nil {
		return nil
	}
	t := n.coord.Table()
	if t == nil {
		return nil
	}
	shard, ok := t.Shards[cmd.ShardID]
	if !ok ||
		shard.Epoch != cmd.ExpectedEpoch ||
		shard.Term != cmd.ExpectedTerm ||
		shard.Primary == "" ||
		shard.Primary != cmd.ProposerNodeID ||
		shard.PrimaryBootID == "" ||
		shard.PrimaryBootID != cmd.ProposerBootID ||
		!t.IsPrimaryBootCurrent(cmd.ShardID) ||
		shard.MinCommittedTerm != shard.Term {
		return nil
	}
	node, ok := t.Nodes[cmd.NodeID]
	if !ok || node.Removed || node.Degraded || node.Drain {
		return nil
	}
	if !slices.Contains(shard.Replicas, cmd.NodeID) || slices.Contains(shard.InSync, cmd.NodeID) {
		return nil
	}
	if cmd.Type == CmdBeginExpand && slices.Contains(shard.Expanding, cmd.NodeID) {
		return nil
	}
	if cmd.Type == CmdExpandInSync && !slices.Contains(shard.Expanding, cmd.NodeID) {
		return nil
	}
	nowMono, _ := n.clockTimes()
	if !n.cfg.Controller.CheckExpandAntiFlapGate(cmd.NodeID, cmd.ShardID, nowMono) {
		return fmt.Errorf("%w: anti-flap cooldown or apply latency gate", ErrCircuitBreakerOpen)
	}
	return nil
}

func (n *Node) requireCoordinatorLeader() error {
	if n.coord == nil {
		return errors.New("cluster: coordinator not configured on node")
	}
	if !n.coord.IsLeader() {
		return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
	}
	return nil
}

// ControllerConfig returns base with Clock, Transport, TransferPrimaryFunc, and
// PrimaryShrinkFunc wired to this node when unset so controllers execute
// primary-owned transfers, route planned shrinks through the live primary, and
// drive live partition migrations.
func (n *Node) ControllerConfig(base ControllerConfig) ControllerConfig {
	if base.Clock == nil {
		base.Clock = n.clock
	}
	if base.Transport == nil {
		base.Transport = n.transport
	}
	if base.TransferPrimaryFunc == nil {
		base.TransferPrimaryFunc = n.SendTransferPrimary
	}
	if base.PrimaryShrinkFunc == nil {
		base.PrimaryShrinkFunc = n.SendPrimaryShrink
	}
	return base
}

// SendTransferPrimary instructs the current primary on fromNodeID to execute a
// primary-owned planned leadership transfer to toNodeID at expectedTerm. It
// matches the ControllerConfig.TransferPrimaryFunc signature.
func (n *Node) SendTransferPrimary(
	ctx context.Context,
	fromNodeID string,
	shardID uint32,
	toNodeID string,
	expectedTerm uint64,
) error {
	if fromNodeID == "" {
		return ErrNotPrimary
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = withClockTimeout(ctx, n.clock, 5*time.Second)
		defer cancel()
	}
	if fromNodeID == n.cfg.NodeID {
		rep := n.Replica(shardID)
		if rep == nil {
			return ErrNotPrimary
		}
		n.mu.Lock()
		delete(n.lastShardLeases, shardID)
		n.mu.Unlock()
		return rep.ExecuteTransferPrimary(ctx, toNodeID, expectedTerm)
	}
	if n.transport == nil {
		return errors.New("cluster: node transport required for remote primary transfer")
	}
	fromAddr := n.resolveNodeAddr(n.currentTable(), fromNodeID)
	req := TransferPrimaryReqMsg{
		ShardID:      shardID,
		ExpectedTerm: expectedTerm,
		TargetNodeID: toNodeID,
	}
	respID, respBytes, err := n.transport.Call(ctx, fromAddr, MsgTransferPrimaryReq, EncodeTransferPrimaryReq(req))
	if err != nil {
		return fmt.Errorf("cluster: transfer primary rpc to %s: %w", fromAddr, err)
	}
	if respID != MsgTransferPrimaryResp {
		return fmt.Errorf("%w: unexpected transfer primary response id %d", ErrInvalidMessage, respID)
	}
	resp, err := DecodeTransferPrimaryResp(respBytes)
	if err != nil {
		return err
	}
	if !resp.OK {
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return wErr
		}
		return fmt.Errorf("cluster: primary transfer failed on %s", fromNodeID)
	}
	return nil
}

// SendPrimaryShrink asks the live shard primary on primaryNodeID to verify its
// ownership and lease and propose CmdShrinkInSync for targetNodeID using its
// own (ProposerNodeID, ProposerBootID, ExpectedTerm, ExpectedEpoch). It matches
// the ControllerConfig.PrimaryShrinkFunc signature.
func (n *Node) SendPrimaryShrink(
	ctx context.Context,
	primaryNodeID string,
	shardID uint32,
	targetNodeID string,
	expectedTerm uint64,
	expectedEpoch uint64,
) error {
	if primaryNodeID == "" {
		return ErrNotPrimary
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = withClockTimeout(ctx, n.clock, 2*time.Second)
		defer cancel()
	}
	if primaryNodeID == n.cfg.NodeID {
		rep := n.Replica(shardID)
		if rep == nil {
			return ErrNotPrimary
		}
		return rep.ProposeShrinkMember(ctx, targetNodeID, expectedTerm, expectedEpoch)
	}
	if n.transport == nil {
		return errors.New("cluster: node transport required for remote primary shrink")
	}
	addr := n.resolveNodeAddr(n.currentTable(), primaryNodeID)
	req := PrimaryShrinkReqMsg{
		ShardID:       shardID,
		ExpectedTerm:  expectedTerm,
		ExpectedEpoch: expectedEpoch,
		TargetNodeID:  targetNodeID,
	}
	respID, respBytes, err := n.transport.Call(ctx, addr, MsgPrimaryShrinkReq, EncodePrimaryShrinkReq(req))
	if err != nil {
		return fmt.Errorf("cluster: primary shrink rpc to %s: %w", addr, err)
	}
	if respID != MsgPrimaryShrinkResp {
		return fmt.Errorf("%w: unexpected primary shrink response id %d", ErrInvalidMessage, respID)
	}
	resp, err := DecodePrimaryShrinkResp(respBytes)
	if err != nil {
		return err
	}
	if !resp.OK {
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return wErr
		}
		return fmt.Errorf("cluster: primary shrink failed on %s", primaryNodeID)
	}
	return nil
}

func (n *Node) executeTransferPrimary(ctx context.Context, shardID uint32, toNodeID string) error {
	if toNodeID == "" {
		return fmt.Errorf("%w: target node ID is required", ErrInvalidCommand)
	}
	tbl := n.coord.Table()
	if tbl == nil {
		return ErrShardNotFound
	}
	shard, ok := tbl.Shard(shardID)
	if !ok {
		return fmt.Errorf("%w: shard %d", ErrShardNotFound, shardID)
	}
	if shard.Primary == toNodeID {
		return nil
	}
	if !slices.Contains(shard.InSync, toNodeID) {
		return fmt.Errorf("%w: target %q is not in sync on shard %d", ErrInvalidCommand, toNodeID, shardID)
	}
	if reports := n.coord.LatestReports(); reports != nil {
		if reason, ineligible := transferTargetReportIneligible(tbl, shard, toNodeID, reports, n.clock.MonoNow(), tbl.LeaseTTL(), false); ineligible {
			return fmt.Errorf("%w: target %q is not eligible for transfer (%s)", ErrInvalidCommand, toNodeID, reason)
		}
	}
	if shard.Primary == "" {
		return fmt.Errorf("%w: shard %d has no primary", ErrNotPrimary, shardID)
	}

	if err := n.SendTransferPrimary(ctx, shard.Primary, shardID, toNodeID, shard.Term); err != nil {
		if errors.Is(err, ErrNotLeader) {
			return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		return err
	}

	// Wait briefly for the newly promoted primary to confirm its term barrier
	// so subsequent client traffic immediately observes an open primary.
	if nextTbl := n.coord.Table(); nextTbl != nil {
		if nextShard, ok := nextTbl.Shard(shardID); ok && nextShard.Term > shard.Term {
			n.waitTermBarrier(ctx, nextTbl.Version, shardID, nextShard.Term)
		}
	}
	return nil
}

func (n *Node) waitTermBarrier(ctx context.Context, curVer uint64, shardID uint32, targetTerm uint64) {
	waitCtx, cancel := withClockTimeout(ctx, n.clock, 2*time.Second)
	defer cancel()
	ver := curVer
	for {
		tbl := n.coord.Table()
		if tbl != nil {
			if sr, ok := tbl.Shard(shardID); ok && sr.MinCommittedTerm >= targetTerm {
				return
			}
			if tbl.Version > ver {
				ver = tbl.Version
			}
		}
		next, err := n.coord.Watch(waitCtx, ver)
		if err != nil || next == nil {
			return
		}
		ver = next.Version
	}
}

func (n *Node) executeMoveShard(ctx context.Context, shardID uint32, fromNodeID, toNodeID string) error {
	if fromNodeID == "" || toNodeID == "" || fromNodeID == toNodeID {
		return fmt.Errorf("%w: invalid move %q -> %q", ErrInvalidCommand, fromNodeID, toNodeID)
	}

	watchWhileLeader := func(afterVer uint64) error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !n.coord.IsLeader() {
				return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
			}
			if n.cfg.Controller != nil {
				n.cfg.Controller.RegisterReplicaMove(shardID, fromNodeID, toNodeID)
			}
			watchCtx, cancel := withClockTimeout(ctx, n.clock, 250*time.Millisecond)
			_, err := n.coord.Watch(watchCtx, afterVer)
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(watchCtx), context.DeadlineExceeded)
			cancel()
			if err == nil {
				return nil
			}
			if timedOut && ctx.Err() == nil {
				continue
			}
			return err
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !n.coord.IsLeader() {
			return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		tbl := n.coord.Table()
		if tbl == nil {
			return ErrShardNotFound
		}
		shard, ok := tbl.Shard(shardID)
		if !ok {
			return fmt.Errorf("%w: shard %d", ErrShardNotFound, shardID)
		}

		// Already moved.
		if !slices.Contains(shard.Replicas, fromNodeID) && slices.Contains(shard.InSync, toNodeID) {
			return nil
		}
		if !slices.Contains(shard.Replicas, fromNodeID) {
			return fmt.Errorf("%w: source node %q is not a replica of shard %d", ErrInvalidCommand, fromNodeID, shardID)
		}

		// Register the admin move direction with the local leader controller
		// before adding toNodeID so rebalanceReplicas never mistakes the
		// catching-up target for an already-shrunk excess replica.
		if n.cfg.Controller != nil {
			n.cfg.Controller.RegisterReplicaMove(shardID, fromNodeID, toNodeID)
		}

		// Add replacement replica first to create a temporary RF+1 replica set.
		if !slices.Contains(shard.Replicas, toNodeID) {
			_, err := n.coord.Propose(ctx, Command{
				Type:          CmdAddReplica,
				ShardID:       shardID,
				ExpectedEpoch: shard.Epoch,
				NodeID:        toNodeID,
			})
			if errors.Is(err, ErrEpochMismatch) {
				continue
			}
			if errors.Is(err, ErrNotLeader) {
				return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
			}
			if err != nil {
				return err
			}
			continue
		}

		// Wait until toNodeID completes catchup and joins InSync so RF never dips.
		if !slices.Contains(shard.InSync, toNodeID) {
			if err := watchWhileLeader(tbl.Version); err != nil {
				return err
			}
			continue
		}

		// If fromNodeID is currently primary, perform a zero-RF-dip planned transfer.
		if shard.Primary == fromNodeID {
			if reports := n.coord.LatestReports(); reports != nil {
				if rep, hasRep := reports[toNodeID]; hasRep {
					if sr, hasSR := rep.Report.Shards[shardID]; hasSR && sr.Epoch < shard.Epoch {
						if _, ineligible := transferTargetReportIneligible(tbl, shard, toNodeID, reports, n.clock.MonoNow(), tbl.LeaseTTL(), true); ineligible {
							if sleepErr := sleepClock(ctx, n.clock, 15*time.Millisecond); sleepErr != nil {
								return sleepErr
							}
							continue
						}
					}
				}
			}
			if err := n.executeTransferPrimary(ctx, shardID, toNodeID); err != nil {
				return err
			}
			continue
		}

		// Remove fromNodeID from InSync only when remaining ISR satisfies RF,
		// routing the shrink through the live shard primary so mandatory
		// proposer identity checks are always enforced.
		if slices.Contains(shard.InSync, fromNodeID) {
			if len(shard.InSync)-1 < tbl.RF {
				if err := watchWhileLeader(tbl.Version); err != nil {
					return err
				}
				continue
			}
			err := n.SendPrimaryShrink(ctx, shard.Primary, shardID, fromNodeID, shard.Term, shard.Epoch)
			if errors.Is(err, ErrEpochMismatch) || errors.Is(err, ErrTermStale) || errors.Is(err, ErrNotPrimary) {
				if sleepErr := sleepClock(ctx, n.clock, 25*time.Millisecond); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			if errors.Is(err, ErrNotLeader) {
				return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
			}
			if err != nil {
				return err
			}
			continue
		}

		// Remove fromNodeID from Replicas to complete the RF+1 move.
		if slices.Contains(shard.Replicas, fromNodeID) {
			_, err := n.coord.Propose(ctx, Command{
				Type:          CmdRemoveReplica,
				ShardID:       shardID,
				ExpectedEpoch: shard.Epoch,
				NodeID:        fromNodeID,
			})
			if errors.Is(err, ErrEpochMismatch) {
				continue
			}
			if errors.Is(err, ErrNotLeader) {
				return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
}

func (n *Node) executeForceRemoveMember(ctx context.Context, shardID uint32, nodeID string) error {
	if nodeID == "" {
		return fmt.Errorf("%w: target node ID is required", ErrInvalidCommand)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		tbl := n.coord.Table()
		if tbl == nil {
			return ErrShardNotFound
		}
		shard, ok := tbl.Shard(shardID)
		if !ok {
			return fmt.Errorf("%w: shard %d", ErrShardNotFound, shardID)
		}
		_, err := n.coord.Propose(ctx, Command{
			Type:          CmdShrinkInSync,
			ShardID:       shardID,
			ExpectedEpoch: shard.Epoch,
			ExpectedTerm:  shard.Term,
			NodeID:        nodeID,
			Force:         true,
		})
		if errors.Is(err, ErrEpochMismatch) {
			continue
		}
		if errors.Is(err, ErrNotLeader) {
			return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		return err
	}
}

func (n *Node) executeForceElect(ctx context.Context, shardID uint32, candidateNodeID string, allowDataLoss bool) error {
	if candidateNodeID == "" {
		return fmt.Errorf("%w: candidate node ID is required", ErrInvalidCommand)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.requireCoordinatorLeader(); err != nil {
			return err
		}
		tbl := n.coord.Table()
		if tbl == nil {
			return ErrShardNotFound
		}
		shard, ok := tbl.Shard(shardID)
		if !ok {
			return fmt.Errorf("%w: shard %d", ErrShardNotFound, shardID)
		}
		reports := n.coord.LatestReports()
		cand := reports[candidateNodeID].Report.Shards[shardID]
		if cand.KeptData {
			if !allowDataLoss || hasOtherNonRemovedReplica(tbl, shard, candidateNodeID) {
				return fmt.Errorf("%w: replica %s of shard %d keeps local data with an install marker and cannot be elected primary directly while other replicas remain (see RB-13)",
					ErrInvalidCommand, candidateNodeID, shardID)
			}
		}
		if cand.DurableLSN == 0 {
			// Other replicas install from the new primary, so electing an empty
			// candidate would cause them to wipe the files they keep.
			for _, id := range shard.Replicas {
				if id == candidateNodeID {
					continue
				}
				if row, exists := tbl.Node(id); exists && row.Removed {
					continue
				}
				if reports[id].Report.Shards[shardID].KeptData {
					return fmt.Errorf("%w: replica %s of shard %d has no data, and replica %s keeps data that this election would delete",
						ErrInvalidCommand, candidateNodeID, shardID, id)
				}
			}
		}
		candBoot := tbl.Nodes[candidateNodeID].BootID
		_, err := n.coord.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         shardID,
			ExpectedEpoch:   shard.Epoch,
			ExpectedTerm:    shard.Term,
			NodeID:          candidateNodeID,
			CandidateBootID: candBoot,
			NewInSync:       []string{candidateNodeID},
			Force:           true,
			AllowDataLoss:   allowDataLoss,
		})
		if errors.Is(err, ErrEpochMismatch) {
			continue
		}
		if errors.Is(err, ErrNotLeader) {
			return &NotLeaderError{LeaderAddr: n.coord.LeaderAddr()}
		}
		return err
	}
}
